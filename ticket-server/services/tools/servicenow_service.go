package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services/ticket"
	"nudgebee/tickets-server/utils"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	servicenowsdkgo "github.com/michaeldcanady/servicenow-sdk-go"
	"github.com/michaeldcanady/servicenow-sdk-go/credentials"
	tableapi "github.com/michaeldcanady/servicenow-sdk-go/table-api"
	nethttplibrary "github.com/microsoft/kiota-http-go"
)

const (
	servicenowGetTimeout = 10 * time.Second
	servicenowGetMaxBody = 4 << 20 // 4 MiB — incident records can be large with full enrichment
)

// servicenowRequestTimeout bounds every SDK-backed ServiceNow HTTP request, so an
// unresponsive instance cannot hold a ticket-service slot open. A var so tests can shorten it.
var servicenowRequestTimeout = 60 * time.Second

type ServiceNowService struct{}

var _ ticket.IncidentManager = (*ServiceNowService)(nil)

// ServiceNowHost strips the scheme and any trailing slash from a configured
// ServiceNow instance URL, so callers can append a path with a single leading
// slash. Whitespace and a trailing slash on the saved URL otherwise survive
// TrimPrefix and produce a double slash wherever the host is used (#40217).
func ServiceNowHost(rawURL string) string {
	host := strings.TrimSpace(rawURL)
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	return strings.TrimRight(host, "/")
}

func init() {
	ticket.RegisterIncidentManager("servicenow", &ServiceNowService{})
}

func (s *ServiceNowService) Create(ctx *gin.Context, config models.TicketConfigurations, t models.Ticket) (models.Ticket, error) {
	return CreateServiceNowIncident(ctx, config, t)
}

func (s *ServiceNowService) GetCreateMeta(ctx *gin.Context, config models.TicketConfigurations, projectKey string) (interface{}, error) {
	return FetchServiceNowIncidentCreateMeta(ctx, config, projectKey)
}

// FetchServiceNowIncidentCreateMeta builds the create-meta template for a ServiceNow
// incident: static impact and urgency lists, a live list of
// assignable users from the sys_user table, and summary/description. ServiceNow has
// no labels concept. Matches the shared {"data": [Template, ...]} shape.
func FetchServiceNowIncidentCreateMeta(ctx *gin.Context, config models.TicketConfigurations, _ string) (any, error) {
	template := Template{
		Name: "ServiceNow Incident",
		Fields: map[string]FieldInfo{
			"assignee": {
				AllowedValues: fetchServiceNowUsers(ctx, config),
				Key:           "assignee",
				Name:          "Assignee",
				Required:      false,
				Type:          "select",
			},
			// Impact and Urgency are ServiceNow's own inputs; it derives Priority from
			// them, so Priority itself is never asked for, and neither field is tagged as a
			// severity source. Both are optional: the create modal pre-selects the defaults
			// and create falls back to Impact Medium / Urgency Low for callers that omit them.
			// Ids are the raw 1/2/3 codes.
			"impact": {
				AllowedValues: serviceNowLevelOptions(),
				Key:           "impact",
				Name:          "Impact",
				Required:      false,
				Type:          "select",
			},
			"urgency": {
				AllowedValues: serviceNowLevelOptions(),
				Key:           "urgency",
				Name:          "Urgency",
				Required:      false,
				Type:          "select",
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

	return map[string]interface{}{"data": []Template{template}}, nil
}

func serviceNowLevelOptions() []interface{} {
	return []interface{}{
		map[string]interface{}{"id": "1", "name": "High", "value": "High"},
		map[string]interface{}{"id": "2", "name": "Medium", "value": "Medium"},
		map[string]interface{}{"id": "3", "name": "Low", "value": "Low"},
	}
}

// ServiceNow assignee metadata is paged to avoid silently truncating the
// assignee dropdown on instances with many active users.
const (
	// serviceNowUserPageSize is the per-request sys_user limit.
	serviceNowUserPageSize = 100
	// serviceNowUserFetchCap bounds the total users fetched across all pages.
	serviceNowUserFetchCap = 500
)

// fetchServiceNowUsers returns active sys_user records as assignee options
// ({id, name, value: sys_id}). On any error it logs and returns an empty list so
// the create-meta template still renders (assignee just stays unseeded).
func fetchServiceNowUsers(ctx *gin.Context, config models.TicketConfigurations) []interface{} {
	tableBuilder, err := newServiceNowTableBuilder(config, "sys_user")
	if err != nil {
		slog.Warn("ServiceNow: failed to build sys_user table client", "error", err)
		return []interface{}{}
	}

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{
			Query:  "active=true^ORDERBYname",
			Fields: []string{"sys_id", "name", "user_name", "email"},
			Limit:  serviceNowUserPageSize,
		},
	}

	users := make([]interface{}, 0, serviceNowUserPageSize)
	// Page through sys_user records (ServiceNow caps a single response well below
	// large user directories) up to a sane bound so the assignee dropdown is not
	// silently truncated at the first page.
	for offset := 0; offset < serviceNowUserFetchCap; offset += serviceNowUserPageSize {
		getConfig.QueryParameters.Offset = offset

		collectionResponse, err := tableBuilder.Get(ctx, getConfig)
		if err != nil {
			slog.Warn("ServiceNow: failed to fetch sys_user records", "offset", offset, "error", err)
			break
		}
		results, err := collectionResponse.GetResult()
		if err != nil {
			slog.Warn("ServiceNow: failed to read sys_user results", "offset", offset, "error", err)
			break
		}

		for _, record := range results {
			sysID, _ := getRecordStringValue(record, "sys_id")
			if sysID == "" {
				continue
			}
			name, _ := getRecordStringValue(record, "name")
			if name == "" {
				name, _ = getRecordStringValue(record, "user_name")
			}
			if name == "" {
				name, _ = getRecordStringValue(record, "email")
			}
			if name == "" {
				name = "Unknown User (" + sysID + ")"
			}
			users = append(users, map[string]interface{}{
				"id":    sysID,
				"name":  name,
				"value": sysID,
			})
		}

		// Last page reached when ServiceNow returns fewer than a full page.
		if len(results) < serviceNowUserPageSize {
			break
		}
	}
	return users
}

func (s *ServiceNowService) AddComment(ctx *gin.Context, config models.TicketConfigurations, t models.Ticket) error {
	return AddServiceNowIncidentComment(ctx, config, t)
}

func (s *ServiceNowService) GetComments(ctx *gin.Context, config models.TicketConfigurations, ticketID string) ([]models.Comments, error) {
	if err := utils.ValidateServiceNowTicketID(ticketID); err != nil {
		return nil, fmt.Errorf("invalid incident ID: %w", err)
	}
	return fetchServiceNowIncidentComments(ctx, config, ticketID)
}

// fetchServiceNowIncidentComments reads the incident's customer-visible comments
// and internal work notes from sys_journal_field, oldest first.
func fetchServiceNowIncidentComments(ctx context.Context, config models.TicketConfigurations, ticketID string) ([]models.Comments, error) {
	record, err := getServiceNowIncidentRecord(ctx, config, ticketID)
	if err != nil {
		return nil, err
	}
	sysID := refValue(record["sys_id"])
	if sysID == "" {
		return nil, fmt.Errorf("incident %s has no sys_id", ticketID)
	}

	base := strings.TrimRight(config.URL, "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	q := url.Values{}
	q.Set("sysparm_query", "element_id="+sysID+"^elementINcomments,work_notes^ORDERBYsys_created_on")
	q.Set("sysparm_fields", "value,sys_created_by,sys_created_on")
	endpoint := fmt.Sprintf("%s/api/now/table/sys_journal_field?%s", base, q.Encode())

	httpCtx, cancel := context.WithTimeout(ctx, servicenowGetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(httpCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("snow comments: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(config.Username, config.Password)

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("snow comments: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, servicenowGetMaxBody))
	if err != nil {
		return nil, fmt.Errorf("snow comments: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("snow comments: returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := checkServiceNowJSONBody("snow comments", resp, body); err != nil {
		return nil, err
	}

	var envelope struct {
		Result []struct {
			Value     string `json:"value"`
			CreatedBy string `json:"sys_created_by"`
			CreatedOn string `json:"sys_created_on"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("snow comments: unmarshal: %w", err)
	}

	comments := make([]models.Comments, 0, len(envelope.Result))
	for _, r := range envelope.Result {
		comments = append(comments, models.Comments{
			Author:  r.CreatedBy,
			Comment: r.Value,
			Created: r.CreatedOn,
			Updated: r.CreatedOn,
		})
	}

	attachments, err := fetchServiceNowIncidentAttachments(ctx, config, base, sysID)
	if err != nil {
		// An attachment-listing failure shouldn't hide the comments that did
		// load - surface what we have rather than failing the whole thread.
		slog.Error("snow attachments: failed to list, returning comments only", "ticketID", ticketID, "error", err)
		return comments, nil
	}
	comments = append(comments, attachments...)

	// ServiceNow's sys_created_on ("yyyy-MM-dd HH:mm:ss") sorts correctly as a
	// plain string, same as the ORDERBYsys_created_on the journal query already
	// relies on - needed here because attachments are a second, separately
	// fetched source merged into the same oldest-first timeline.
	sort.SliceStable(comments, func(i, j int) bool { return comments[i].Created < comments[j].Created })

	return comments, nil
}

// fetchServiceNowIncidentAttachments lists files uploaded to the incident's
// activity stream. Unlike comments/work_notes, ServiceNow stores these in a
// separate sys_attachment table with no reference back to any journal entry, so
// each becomes its own timeline entry (Comment == "") rather than being attached
// to a particular comment.
func fetchServiceNowIncidentAttachments(ctx context.Context, config models.TicketConfigurations, base, sysID string) ([]models.Comments, error) {
	q := url.Values{}
	q.Set("sysparm_query", "table_name=incident^table_sys_id="+sysID)
	q.Set("sysparm_fields", "sys_id,file_name,content_type,sys_created_by,sys_created_on")
	endpoint := fmt.Sprintf("%s/api/now/table/sys_attachment?%s", base, q.Encode())

	httpCtx, cancel := context.WithTimeout(ctx, servicenowGetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(httpCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("snow attachments: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(config.Username, config.Password)

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("snow attachments: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, servicenowGetMaxBody))
	if err != nil {
		return nil, fmt.Errorf("snow attachments: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("snow attachments: returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := checkServiceNowJSONBody("snow attachments", resp, body); err != nil {
		return nil, err
	}

	var envelope struct {
		Result []struct {
			SysID       string `json:"sys_id"`
			FileName    string `json:"file_name"`
			ContentType string `json:"content_type"`
			CreatedBy   string `json:"sys_created_by"`
			CreatedOn   string `json:"sys_created_on"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("snow attachments: unmarshal: %w", err)
	}

	entries := make([]models.Comments, 0, len(envelope.Result))
	for _, r := range envelope.Result {
		entries = append(entries, models.Comments{
			Author:  r.CreatedBy,
			Created: r.CreatedOn,
			Updated: r.CreatedOn,
			Attachments: []models.CommentAttachment{{
				ID:          r.SysID,
				Name:        r.FileName,
				ContentType: r.ContentType,
			}},
		})
	}
	return entries, nil
}

// serviceNowAttachmentListed reports whether attachmentID is one of the
// attachments in an incident's timeline entries.
func serviceNowAttachmentListed(entries []models.Comments, attachmentID string) bool {
	for _, e := range entries {
		for _, a := range e.Attachments {
			if a.ID == attachmentID {
				return true
			}
		}
	}
	return false
}

// GetAttachment streams a ServiceNow incident attachment's bytes. The browser
// cannot fetch ServiceNow's attachment URL directly - it requires the same
// instance credentials this request authenticates with, which only ticket-server
// holds - so callers must proxy through this rather than linking the file URL.
func (s *ServiceNowService) GetAttachment(ctx *gin.Context, config models.TicketConfigurations, ticketID, attachmentID string) (string, io.ReadCloser, error) {
	if err := utils.ValidateServiceNowTicketID(ticketID); err != nil {
		return "", nil, fmt.Errorf("invalid incident ID: %w", err)
	}
	base := strings.TrimRight(config.URL, "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	// The file endpoint takes the attachment's sys_id alone, so it is checked
	// against the incident's own attachments (the list its timeline shows) first.
	record, err := getServiceNowIncidentRecord(ctx, config, ticketID)
	if err != nil {
		return "", nil, fmt.Errorf("snow get attachment: load incident: %w", err)
	}
	sysID := refValue(record["sys_id"])
	if sysID == "" {
		return "", nil, fmt.Errorf("incident %s has no sys_id", ticketID)
	}
	onIncident, err := fetchServiceNowIncidentAttachments(ctx, config, base, sysID)
	if err != nil {
		return "", nil, fmt.Errorf("snow get attachment: list incident attachments: %w", err)
	}
	if !serviceNowAttachmentListed(onIncident, attachmentID) {
		return "", nil, ticket.ErrAttachmentNotOnTicket
	}
	endpoint := fmt.Sprintf("%s/api/now/attachment/%s/file", base, url.PathEscape(attachmentID))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, fmt.Errorf("snow get attachment: build request: %w", err)
	}
	req.SetBasicAuth(config.Username, config.Password)

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("snow get attachment: request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, servicenowGetMaxBody))
		return "", nil, fmt.Errorf("snow get attachment: returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// ServiceNow appends a `;charset=UTF-8` to binary attachment Content-Types
	// (nonsensical for an image, but what it returns) - strip to the bare MIME
	// type so the browser's <img> handling isn't given a malformed hint.
	contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return strings.TrimSpace(contentType), resp.Body, nil
}

// getRecordStringValue extracts a string value from a TableRecord field.
func getRecordStringValue(record *tableapi.TableRecord, key string) (string, error) {
	elem, err := record.Get(key)
	if err != nil {
		return "", err
	}
	val, err := elem.GetValue()
	if err != nil {
		return "", err
	}
	strVal, err := val.GetStringValue()
	if err != nil {
		return "", err
	}
	if strVal == nil {
		return "", nil
	}
	return *strVal, nil
}

// newServiceNowTableBuilder creates a ServiceNow client and table request builder.
func newServiceNowTableBuilder(config models.TicketConfigurations, tableName string) (*tableapi.TableRequestBuilder2[*tableapi.TableRecord], error) {
	cred := credentials.NewBasicProvider(config.Username, config.Password)
	baseURL := utils.NormalizeServiceNowBaseURL(config.URL)
	// Start from kiota's default client so its retry and redirect middleware stay; a bare
	// http.Client would drop them. Only the per-request timeout is set.
	httpClient := nethttplibrary.GetDefaultClient()
	httpClient.Timeout = servicenowRequestTimeout
	client, err := servicenowsdkgo.NewServiceNowServiceClient(
		servicenowsdkgo.WithAuthenticationProvider(cred),
		servicenowsdkgo.WithURL(baseURL),
		servicenowsdkgo.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create ServiceNow client: %w", err)
	}
	return tableapi.NewDefaultTableRequestBuilder2Internal(map[string]string{
		"baseurl": baseURL,
		"table":   tableName,
	}, client.GetRequestAdapter()), nil
}

func (s *ServiceNowService) Get(ctx *gin.Context, config models.TicketConfigurations, ticketID string) (*models.Ticket, error) {
	// Direct Table API call with sysparm_display_value=all so reference fields
	// (cmdb_ci, business_service, caller_id, …) come back as
	// {"value": "...", "display_value": "..."} and every u_* / business_*
	// field is included. We bypass the SDK here (used elsewhere in this file
	// for backward compatibility) because the SDK's TableRecord parser
	// doesn't expose the raw key set, which we need to populate Ticket.Raw.
	record, err := getServiceNowIncidentRecord(ctx, config, ticketID)
	if err != nil {
		return nil, err
	}

	number := refOrString(record["number"])
	shortDesc := refOrString(record["short_description"])
	description := refOrString(record["description"])
	state := refValue(record["state"])       // raw value preferred for state-code mapping
	priority := refValue(record["priority"]) // derived from impact x urgency; what users see in ServiceNow
	sysID := refValue(record["sys_id"])
	createdOnStr := refValue(record["sys_created_on"])
	updatedOnStr := refValue(record["sys_updated_on"])
	// assigned_to / opened_by are reference fields; prefer their display_value
	// (a person's name) over the bare sys_id.
	assignedTo := refOrString(record["assigned_to"])
	openedBy := refOrString(record["opened_by"])

	var createdAt *time.Time
	if createdOnStr != "" {
		// ServiceNow datetime format
		parsed, perr := time.Parse("2006-01-02 15:04:05", createdOnStr)
		if perr == nil {
			createdAt = &parsed
		}
	}

	var updatedAt *time.Time
	if updatedOnStr != "" {
		parsed, perr := time.Parse("2006-01-02 15:04:05", updatedOnStr)
		if perr == nil {
			updatedAt = &parsed
		}
	}

	var assignees []string
	if assignedTo != "" {
		assignees = []string{assignedTo}
	}

	return &models.Ticket{
		TicketID:    number,
		Title:       shortDesc,
		Description: description,
		Status:      mapServiceNowState(state),
		Severity:    severityFromExistingRecord(priority),
		Assignee:    assignedTo,
		Assignees:   assignees,
		Reporter:    openedBy,
		Platform:    "servicenow",
		URL:         fmt.Sprintf("https://%s/incident.do?sys_id=%s", ServiceNowHost(config.URL), sysID),
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		Raw:         record,
	}, nil
}

// getServiceNowIncidentRecord performs a single GET against the Table API for
// an incident identified by its number (e.g. INC0010072). Returns the full
// record map with reference fields in {value, display_value} shape. Bypasses
// the SDK so callers can introspect the full key set (the SDK keeps that
// list unexported on TableRecord).
func getServiceNowIncidentRecord(ctx context.Context, config models.TicketConfigurations, ticketID string) (map[string]any, error) {
	// SNOW query operators (^, =, <, >, !, …) embedded in the ticket id
	// would let an attacker rewrite the WHERE clause. Reject anything
	// outside the safe charset before composing the query.
	sanitizedID, err := sanitizeServiceNowQueryValue(ticketID)
	if err != nil {
		return nil, fmt.Errorf("invalid ticket ID: %w", err)
	}

	base := strings.TrimRight(config.URL, "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}

	q := url.Values{}
	q.Set("sysparm_query", "number="+sanitizedID)
	q.Set("sysparm_limit", "1")
	q.Set("sysparm_display_value", "all")
	q.Set("sysparm_exclude_reference_link", "true")
	endpoint := fmt.Sprintf("%s/api/now/table/incident?%s", base, q.Encode())

	httpCtx, cancel := context.WithTimeout(ctx, servicenowGetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(httpCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("snow get: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(config.Username, config.Password)

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("snow get: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, rerr := io.ReadAll(io.LimitReader(resp.Body, servicenowGetMaxBody))
	if rerr != nil {
		return nil, fmt.Errorf("snow get: read body: %w", rerr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("snow get: returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if err := checkServiceNowJSONBody("snow get", resp, body); err != nil {
		return nil, err
	}

	var envelope struct {
		Result []map[string]any `json:"result"`
	}
	if jerr := json.Unmarshal(body, &envelope); jerr != nil {
		return nil, fmt.Errorf("snow get: unmarshal: %w", jerr)
	}
	if len(envelope.Result) == 0 {
		return nil, fmt.Errorf("incident not found: %s: %w", ticketID, ticket.ErrNotFound)
	}
	return envelope.Result[0], nil
}

// checkServiceNowJSONBody rejects a 2xx response that is not JSON. An SSO login page
// or a proxy error page arrives with HTTP 200 and would otherwise surface as an
// opaque "invalid character '<'" unmarshal error.
func checkServiceNowJSONBody(op string, resp *http.Response, body []byte) error {
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if strings.Contains(contentType, "text/html") || strings.Contains(contentType, "text/xml") || bytes.HasPrefix(trimmed, []byte("<")) {
		return fmt.Errorf("%s: received an HTML/XML response instead of JSON (check instance URL, SSO, or proxy configuration)", op)
	}
	return nil
}

// refOrString returns display_value when v is a {value, display_value} map,
// or the bare string when v is already a string. Used for human-facing
// fields like short_description and reference fields like cmdb_ci where
// the display form is more useful than the sys_id.
func refOrString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		if dv, ok := t["display_value"].(string); ok && dv != "" {
			return dv
		}
		if rv, ok := t["value"].(string); ok {
			return rv
		}
	}
	return ""
}

// refValue returns the raw (database) value side of a SNOW field, regardless
// of whether the field came back as a scalar string or a {value,
// display_value} map. Used for codes that drive downstream mapping (state,
// urgency) where we want "1" not "New".
func refValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		if rv, ok := t["value"].(string); ok {
			return rv
		}
	}
	return ""
}

// mapServiceNowState maps ServiceNow state numbers to readable status strings.
func mapServiceNowState(state string) string {
	switch state {
	case "1":
		return "New"
	case "2":
		return "In Progress"
	case "3":
		return "On Hold"
	case "6":
		return "Resolved"
	case "7":
		return "Closed"
	case "8":
		return "Canceled"
	default:
		return state
	}
}

// Acknowledge acknowledges a ServiceNow incident by setting state to "In Progress".
func (s *ServiceNowService) Acknowledge(ctx *gin.Context, config models.TicketConfigurations, incidentID string) error {
	if err := utils.ValidateServiceNowTicketID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}
	return updateServiceNowIncidentState(ctx, config, incidentID, "2") // 2 = In Progress
}

// Escalate escalates a ServiceNow incident by updating the escalation level.
func (s *ServiceNowService) Escalate(ctx *gin.Context, config models.TicketConfigurations, incidentID string, escalationPolicy string) error {
	if err := utils.ValidateServiceNowTicketID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}
	// ServiceNow uses escalation field; if not provided, increment by 1
	escalation := "1"
	if escalationPolicy != "" {
		escalation = escalationPolicy
	}
	return updateServiceNowIncidentField(ctx, config, incidentID, "escalation", escalation)
}

// Resolve resolves a ServiceNow incident by setting state to "Resolved".
func (s *ServiceNowService) Resolve(ctx *gin.Context, config models.TicketConfigurations, incidentID string, resolution string) error {
	if err := utils.ValidateServiceNowTicketID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}

	tableBuilder, err := newServiceNowTableBuilder(config, "incident")
	if err != nil {
		return err
	}

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{
			Query:  "number=" + incidentID,
			Fields: []string{"sys_id"},
		},
	}
	response, err := tableBuilder.Get(ctx, getConfig)
	if err != nil {
		return fmt.Errorf("failed to look up incident %s: %w", incidentID, err)
	}
	results, _ := response.GetResult()
	if len(results) == 0 {
		return fmt.Errorf("incident not found: %s", incidentID)
	}

	sysID, _ := getRecordStringValue(results[0], "sys_id")
	itemBuilder := tableBuilder.ById(sysID)

	record := tableapi.NewTableRecord()
	_ = record.SetValue("state", "6") // 6 = Resolved
	if resolution != "" {
		_ = record.SetValue("close_notes", resolution)
	}

	_, err = itemBuilder.Put(ctx, record, nil)
	return err
}

// GetUrgencies returns available urgency levels for ServiceNow.
func (s *ServiceNowService) GetUrgencies() []string {
	return []string{"1", "2", "3"} // 1=High, 2=Medium, 3=Low
}

// updateServiceNowIncidentState updates the state of a ServiceNow incident.
func updateServiceNowIncidentState(ctx context.Context, config models.TicketConfigurations, incidentID string, state string) error {
	return updateServiceNowIncidentField(ctx, config, incidentID, "state", state)
}

// updateServiceNowIncidentField updates a field on a ServiceNow incident.
func updateServiceNowIncidentField(ctx context.Context, config models.TicketConfigurations, incidentID string, field string, value string) error {
	return updateServiceNowIncidentFields(ctx, config, incidentID, map[string]string{field: value})
}

// updateServiceNowIncidentFields updates several fields on an incident with one lookup and one PUT.
func updateServiceNowIncidentFields(ctx context.Context, config models.TicketConfigurations, incidentID string, fields map[string]string) error {
	tableBuilder, err := newServiceNowTableBuilder(config, "incident")
	if err != nil {
		return err
	}

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{
			Query:  "number=" + incidentID,
			Fields: []string{"sys_id"},
		},
	}
	response, err := tableBuilder.Get(ctx, getConfig)
	if err != nil {
		return fmt.Errorf("failed to look up incident %s: %w", incidentID, err)
	}
	results, _ := response.GetResult()
	if len(results) == 0 {
		return fmt.Errorf("incident not found: %s", incidentID)
	}

	sysID, _ := getRecordStringValue(results[0], "sys_id")

	// Raw PUT, not the SDK's itemBuilder.Put: the SDK's error type prefers the
	// response's generic top-level "message" over "detail", the actual reason. #39314.
	host := strings.TrimSuffix(strings.TrimPrefix(config.URL, "https://"), "/")
	apiURL := fmt.Sprintf("https://%s/api/now/v1/table/incident/%s", host, sysID)
	jsonBody, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("failed to marshal update fields: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, apiURL, bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.SetBasicAuth(config.Username, config.Password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		return fmt.Errorf("failed to send update request to ServiceNow: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read ServiceNow response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Error("ServiceNow update rejected", "incident_id", incidentID, "status", resp.StatusCode, "body", string(respBody))
		return fmt.Errorf("ServiceNow rejected the update: %s", serviceNowErrorDetail(respBody))
	}
	return nil
}

// serviceNowErrorDetail prefers "detail" over the often-generic "message".
func serviceNowErrorDetail(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Detail  string `json:"detail"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		trimmed := strings.TrimSpace(string(body))
		// A proxy/gateway in front of ServiceNow can answer with an HTML error page
		// instead of JSON; dumping that into the error would be noise, not a reason.
		if strings.HasPrefix(trimmed, "<") {
			return "ServiceNow returned a non-JSON error page"
		}
		return trimmed
	}
	if parsed.Error.Detail != "" {
		return parsed.Error.Detail
	}
	if parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return string(body)
}

// serviceNowSafeValue allows alphanumeric, spaces, hyphens, underscores, dots, colons, @, and +.
// This blocks ServiceNow query operators (^, =, <, >, !, etc.) to prevent query injection.
var serviceNowSafeValue = regexp.MustCompile(`^[a-zA-Z0-9 _\-\.@:+]+$`)

func sanitizeServiceNowQueryValue(value string) (string, error) {
	if !serviceNowSafeValue.MatchString(value) {
		return "", fmt.Errorf("invalid query value: contains disallowed characters")
	}
	return value, nil
}

// List retrieves incidents from ServiceNow with filtering and pagination.
func (s *ServiceNowService) List(ctx *gin.Context, config models.TicketConfigurations, params models.ListParams) (*models.ListResult, error) {
	tableBuilder, err := newServiceNowTableBuilder(config, "incident")
	if err != nil {
		return nil, err
	}

	// Build query
	var queryParts []string
	if params.Status != "" {
		// Map common status names to ServiceNow states
		state := ""
		switch strings.ToLower(params.Status) {
		case "new", "open":
			state = "1"
		case "in progress", "in_progress":
			state = "2"
		case "on hold", "on_hold":
			state = "3"
		case "resolved":
			state = "6"
		case "closed":
			state = "7"
		default:
			return nil, fmt.Errorf("unsupported status filter: %s", params.Status)
		}
		queryParts = append(queryParts, "state="+state)
	}
	if params.Priority != "" {
		level := getServiceNowPriorityLevel(params.Priority)
		if level == "" {
			return nil, fmt.Errorf("unsupported priority filter: %s", params.Priority)
		}
		queryParts = append(queryParts, "priority="+level)
	}
	if params.Assignee != "" {
		sanitized, err := sanitizeServiceNowQueryValue(params.Assignee)
		if err != nil {
			return nil, fmt.Errorf("invalid assignee filter: %w", err)
		}
		queryParts = append(queryParts, "assigned_to="+sanitized)
	}
	if params.CreatedAfter != "" {
		t, err := time.Parse(time.RFC3339, params.CreatedAfter)
		if err != nil {
			return nil, fmt.Errorf("invalid created_after filter: must be RFC3339 format (e.g. 2026-01-02T15:04:05Z)")
		}
		queryParts = append(queryParts, "sys_created_on>"+t.Format("2006-01-02 15:04:05"))
	}
	if params.CreatedBefore != "" {
		t, err := time.Parse(time.RFC3339, params.CreatedBefore)
		if err != nil {
			return nil, fmt.Errorf("invalid created_before filter: must be RFC3339 format (e.g. 2026-01-02T15:04:05Z)")
		}
		queryParts = append(queryParts, "sys_created_on<"+t.Format("2006-01-02 15:04:05"))
	}

	query := strings.Join(queryParts, "^")

	// Add sort
	orderField := "sys_created_on"
	if params.SortBy == "updated_at" {
		orderField = "sys_updated_on"
	}
	if params.SortOrder == "asc" {
		if query != "" {
			query += "^"
		}
		query += "ORDERBY" + orderField
	} else {
		if query != "" {
			query += "^"
		}
		query += "ORDERBYDESC" + orderField
	}

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{
			Query:  query,
			Fields: []string{"sys_id", "number", "short_description", "state", "priority", "assigned_to", "sys_created_on"},
			// One extra row tells us whether another page exists; it is trimmed below.
			Limit:  params.Limit + 1,
			Offset: params.Offset,
		},
	}

	collectionResponse, err := tableBuilder.Get(ctx, getConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to query ServiceNow incidents: %w", err)
	}

	results, err := collectionResponse.GetResult()
	if err != nil {
		return nil, fmt.Errorf("failed to get ServiceNow results: %w", err)
	}

	hasMore := len(results) > params.Limit
	if hasMore {
		results = results[:params.Limit]
	}
	// The Table API has no cheap count, so the total is only known once the last
	// page is reached; HasMore is the paging signal (see models.ListResult).
	total := 0
	if !hasMore {
		total = params.Offset + len(results)
	}

	tickets := make([]models.Ticket, 0, len(results))
	host := ServiceNowHost(config.URL)
	for _, record := range results {
		number, _ := getRecordStringValue(record, "number")
		shortDesc, _ := getRecordStringValue(record, "short_description")
		state, _ := getRecordStringValue(record, "state")
		priority, _ := getRecordStringValue(record, "priority")
		sysID, _ := getRecordStringValue(record, "sys_id")
		createdOnStr, _ := getRecordStringValue(record, "sys_created_on")

		var createdAt *time.Time
		if createdOnStr != "" {
			if parsed, parseErr := time.Parse("2006-01-02 15:04:05", createdOnStr); parseErr == nil {
				createdAt = &parsed
			}
		}

		tickets = append(tickets, models.Ticket{
			TicketID:  number,
			Title:     shortDesc,
			Status:    mapServiceNowState(state),
			Severity:  severityFromExistingRecord(priority),
			Platform:  "servicenow",
			URL:       fmt.Sprintf("https://%s/incident.do?sys_id=%s", host, sysID),
			CreatedAt: createdAt,
		})
	}

	return &models.ListResult{
		Tickets: tickets,
		Total:   total,
		Limit:   params.Limit,
		Offset:  params.Offset,
		HasMore: hasMore,
	}, nil
}

// serviceNowLevelCode maps an Impact/Urgency choice to ServiceNow's 1/2/3 code. The
// create modal sends the code, the workflow builder sends the option name, and the
// Nubi ticket tool sends a select as {"id": "<code>"}; a JSON number is accepted too. An
// empty value returns "" with no error; anything else is an error rather than a silent default.
func serviceNowLevelCode(name string, v interface{}) (string, error) {
	if m, ok := v.(map[string]interface{}); ok {
		v = m["id"]
	}
	var str string
	switch val := v.(type) {
	case nil:
		return "", nil
	case string:
		str = strings.TrimSpace(val)
	case float64:
		str = strconv.FormatFloat(val, 'f', -1, 64)
	default:
		return "", fmt.Errorf("invalid %s: expected a string or number, got %T", name, v)
	}
	if str == "" {
		return "", nil
	}
	switch strings.ToLower(str) {
	case "1", "high":
		return "1", nil
	case "2", "medium":
		return "2", nil
	case "3", "low":
		return "3", nil
	default:
		return "", fmt.Errorf("invalid %s %q: use High, Medium or Low", name, str)
	}
}

// Impact and Urgency used when the caller supplies none (Medium impact, Low urgency).
const (
	serviceNowDefaultImpact  = "2"
	serviceNowDefaultUrgency = "3"
)

// serviceNowSeverityFromLevels derives the Nudgebee severity from an Impact/Urgency
// pair using ServiceNow's default priority matrix (priority = impact + urgency - 1).
func serviceNowSeverityFromLevels(impact, urgency string) string {
	i, errI := strconv.Atoi(impact)
	u, errU := strconv.Atoi(urgency)
	if errI != nil || errU != nil {
		return getNudgebeeSeverity("")
	}
	return getNudgebeeSeverity(strconv.Itoa(i + u - 1))
}

// serviceNowCreateBody builds the incident fields for a create call.
func serviceNowCreateBody(ticket models.Ticket) (map[string]string, error) {
	body := map[string]string{
		"short_description": ticket.Title,
		"description":       markdownToPlainText(ticket.Description),
		"urgency":           serviceNowDefaultUrgency,
		"impact":            serviceNowDefaultImpact,
	}
	// Severity is never read: the incident is driven by Impact and Urgency alone.
	if fields, ok := ticket.AdditionalFields.(map[string]interface{}); ok {
		for _, key := range []string{"impact", "urgency"} {
			code, err := serviceNowLevelCode(key, fields[key])
			if err != nil {
				return nil, err
			}
			if code != "" {
				body[key] = code
			}
		}
	}
	// Assignee flows in via the basic assignee field as a sys_user sys_id (the
	// create-meta option value); assigned_to accepts that reference directly.
	if ticket.Assignee != "" {
		body["assigned_to"] = ticket.Assignee
	}

	return body, nil
}

func CreateServiceNowIncident(ctx *gin.Context, configuration models.TicketConfigurations, ticket models.Ticket) (models.Ticket, error) {
	host := ServiceNowHost(configuration.URL)
	apiURL := "https://" + host + "/api/now/v1/table/incident"

	body, err := serviceNowCreateBody(ticket)
	if err != nil {
		return models.Ticket{}, err
	}

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return models.Ticket{}, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(jsonBody))
	if err != nil {
		return models.Ticket{}, fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.SetBasicAuth(configuration.Username, configuration.Password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := common.HttpClient().Do(req)
	if err != nil {
		slog.Error("Error creating ServiceNow incident:", "error", slog.AnyValue(err))
		return ticket, fmt.Errorf("failed to send request to ServiceNow: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return ticket, fmt.Errorf("failed to read ServiceNow response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Error("ServiceNow API error", "status", resp.StatusCode, "body", string(respBody))
		return ticket, fmt.Errorf("ServiceNow API returned status %d: %s", resp.StatusCode, string(respBody))
	}
	if err := checkServiceNowJSONBody("snow create", resp, respBody); err != nil {
		return ticket, err
	}

	var result struct {
		Result struct {
			SysID    string `json:"sys_id"`
			Number   string `json:"number"`
			Priority string `json:"priority"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return ticket, fmt.Errorf("failed to parse ServiceNow response: %w", err)
	}

	ticket.TicketID = result.Result.Number
	ticket.Status = "open"
	// ServiceNow's own Priority is authoritative; the matrix-derived value covers a
	// response that omits it.
	ticket.Severity = serviceNowSeverityFromLevels(body["impact"], body["urgency"])
	if result.Result.Priority != "" {
		ticket.Severity = getNudgebeeSeverity(result.Result.Priority)
	}
	ticket.URL = fmt.Sprintf("https://%s/incident.do?sys_id=%s", host, result.Result.SysID)
	ticket.Platform = "servicenow"
	now := time.Now()
	ticket.CreatedAt = &now

	return ticket, nil
}

// getServiceNowPriorityLevel maps a Nudgebee severity to the ServiceNow Priority
// value it is displayed from, the inverse of getNudgebeeSeverity. Unknown returns "".
func getServiceNowPriorityLevel(severity string) string {
	switch strings.ToLower(severity) {
	case "highest", "critical":
		return "1"
	case "high":
		return "2"
	case "medium":
		return "3"
	case "low":
		return "4"
	case "lowest":
		return "5"
	default:
		return ""
	}
}

// getNudgebeeSeverity maps ServiceNow's 1-5 Priority (Critical, High, Moderate,
// Low, Planning) one-to-one onto Nudgebee's five severity tiers. Unknown or
// missing values fall back to "Low", as before — callers that derive a
// default severity for a value the caller never specified (e.g.
// serviceNowSeverityFromLevels, when Impact/Urgency are both blank) rely on
// this to mean "use Low", not "unknown".
func getNudgebeeSeverity(priority string) string {
	switch priority {
	case "1":
		return "Highest"
	case "2":
		return "High"
	case "3":
		return "Medium"
	case "4":
		return "Low"
	case "5":
		return "Lowest"
	default:
		return "Low"
	}
}

// severityFromExistingRecord maps an already-stored incident's raw priority
// to a Nudgebee severity, treating a blank priority (field absent, or hidden
// by the service account's ACL) as unknown rather than falling back to "Low"
// the way getNudgebeeSeverity does for a caller-omitted value. Get/List read
// an existing record, so a blank reading here means "couldn't tell", and
// sync's diffTicketUpdate treats any non-blank Severity as an authoritative
// platform value — without this guard, an unreadable priority would silently
// downgrade a correctly stored severity to "Low" on every sync pass.
func severityFromExistingRecord(priority string) string {
	if priority == "" {
		return ""
	}
	return getNudgebeeSeverity(priority)
}

var (
	mdCodeFenceRe  = regexp.MustCompile("(?s)```[a-zA-Z0-9]*\\n?(.*?)```")
	mdInlineCodeRe = regexp.MustCompile("`([^`\\n]+?)`")
	mdImageRe      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	mdHeaderRe     = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	mdBulletRe     = regexp.MustCompile(`(?m)^(\s*)[-*+]\s+`)
	mdHrRe         = regexp.MustCompile(`(?m)^\s*(?:-{3,}|\*{3,}|={3,})\s*$`)
	mdBoldRe       = regexp.MustCompile(`(?:\*\*|__)(.+?)(?:\*\*|__)`)
	mdItalicAstRe  = regexp.MustCompile(`\*([^*\n]+?)\*`)
	mdItalicUndRe  = regexp.MustCompile(`\b_([^_\n]+?)_\b`)
	mdBlankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// markdownToPlainText performs a best-effort conversion of common Markdown
// syntax to plain text suitable for ServiceNow work_notes/comments fields,
// which render as plain text and would otherwise show raw Markdown characters.
func markdownToPlainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = mdCodeFenceRe.ReplaceAllString(s, "$1")
	s = mdInlineCodeRe.ReplaceAllString(s, "$1")
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1 ($2)")
	s = mdHeaderRe.ReplaceAllString(s, "")
	s = mdBulletRe.ReplaceAllString(s, "$1• ")
	s = mdHrRe.ReplaceAllString(s, "")
	s = mdBoldRe.ReplaceAllString(s, "$1")
	s = mdItalicAstRe.ReplaceAllString(s, "$1")
	s = mdItalicUndRe.ReplaceAllString(s, "$1")
	s = mdBlankLinesRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func AddServiceNowIncidentComment(ctx *gin.Context, configuration models.TicketConfigurations, ticket models.Ticket) error {
	if err := utils.ValidateServiceNowTicketID(ticket.TicketID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}

	tableBuilder, err := newServiceNowTableBuilder(configuration, "incident")
	if err != nil {
		slog.Error("Failed to create ServiceNow client", "error", slog.AnyValue(err))
		return fmt.Errorf("failed to create ServiceNow client: %w", err)
	}

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{
			Query:  "number=" + ticket.TicketID,
			Fields: []string{"sys_id"},
		},
	}

	collectionResponse, err := tableBuilder.Get(ctx, getConfig)
	if err != nil {
		slog.Error("Failed to query ServiceNow incident", "ticket_id", ticket.TicketID, "error", err)
		return fmt.Errorf("failed to query ServiceNow for incident %s: %w", ticket.TicketID, err)
	}

	results, err := collectionResponse.GetResult()
	if err != nil {
		return fmt.Errorf("failed to get results for incident %s: %w", ticket.TicketID, err)
	}

	if len(results) == 0 {
		return fmt.Errorf("incident not found: %s", ticket.TicketID)
	}

	sysID, err := getRecordStringValue(results[0], "sys_id")
	if err != nil {
		return fmt.Errorf("failed to get sys_id for incident %s: %w", ticket.TicketID, err)
	}

	var commentText string
	if ticket.Comment != "" {
		// ServiceNow work_notes renders as plain text by default, so strip
		// Markdown (LLM outputs are typically Markdown) before posting.
		commentText = markdownToPlainText(ticket.Comment)
	} else {
		commentText = fmt.Sprintf(
			"Found *%s* again at *%s*\n\n*Description:*\n%s",
			ticket.Title,
			time.Now().Format("02 Jan 2006 15:04:05"),
			ticket.Description,
		)
	}

	itemBuilder := tableBuilder.ById(sysID)
	record := tableapi.NewTableRecord()
	_ = record.SetValue("work_notes", commentText)

	putResponse, err := itemBuilder.Put(ctx, record, nil)
	if err != nil {
		slog.Error("error updating ServiceNow incident work_notes",
			"ticket_id", ticket.TicketID,
			"sys_id", sysID,
			"error", err)
		return fmt.Errorf("failed to add work_note to ServiceNow incident %s: %w", ticket.TicketID, err)
	}

	slog.Debug("Work note added to ServiceNow incident", "ticket_id", ticket.TicketID, "sys_id", sysID, "response", putResponse)
	return nil
}

// Update updates fields on a ServiceNow incident
func (s *ServiceNowService) Update(ctx *gin.Context, config models.TicketConfigurations, ticketID string, updateFields models.UpdateFields) error {
	if err := utils.ValidateServiceNowTicketID(ticketID); err != nil {
		return fmt.Errorf("invalid ticket ID: %w", err)
	}

	fields := map[string]string{}
	// Only Impact and Urgency drive severity in ServiceNow; a severity value is never
	// read. Each one is written only when supplied, so the other keeps its value.
	for name, raw := range map[string]string{"impact": updateFields.Impact, "urgency": updateFields.Urgency} {
		code, err := serviceNowLevelCode(name, raw)
		if err != nil {
			return err
		}
		if code != "" {
			fields[name] = code
		}
	}
	if updateFields.Severity != "" {
		slog.Warn("ServiceNow: ignoring severity on update; set Impact and Urgency instead", "ticket_id", ticketID, "severity", updateFields.Severity)
	}
	if assignees := updateFields.AssigneeList(); len(assignees) > 0 {
		if len(assignees) > 1 {
			return fmt.Errorf("only a single assignee is supported for ServiceNow; %d were provided", len(assignees))
		}
		fields["assigned_to"] = assignees[0]
	}
	if updateFields.Description != "" {
		fields["description"] = markdownToPlainText(updateFields.Description)
	}
	// ServiceNow does not have a native labels concept; labels are ignored for this platform.
	if updateFields.Status != "" {
		fields["state"] = serviceNowStateCode(updateFields.Status)
	}
	// close_code/close_notes must land in the same PUT as "state": ServiceNow validates
	// a Resolved/Closed transition against the whole write, not field-by-field.
	if code, ok := updateFields.Raw["resolution_code"].(string); ok && code != "" {
		fields["close_code"] = code
	}
	if notes, ok := updateFields.Raw["resolution_notes"].(string); ok && notes != "" {
		fields["close_notes"] = markdownToPlainText(notes)
	}
	if notes, ok := updateFields.Raw["work_notes"].(string); ok && notes != "" {
		fields["work_notes"] = markdownToPlainText(notes)
	}
	if len(fields) == 0 {
		if updateFields.Severity != "" {
			return fmt.Errorf("ServiceNow does not accept a severity; set Impact and Urgency instead")
		}
		return nil
	}

	// One PUT, so a failure leaves the incident untouched and NudgeBee's row (synced only
	// on success) still matches it. Field-by-field writes left it half-changed.
	return updateServiceNowIncidentFields(ctx, config, ticketID, fields)
}

// Transition changes the state of a ServiceNow incident
func (s *ServiceNowService) Transition(ctx *gin.Context, config models.TicketConfigurations, ticketID string, status string) error {
	if err := utils.ValidateServiceNowTicketID(ticketID); err != nil {
		return fmt.Errorf("invalid ticket ID: %w", err)
	}

	return updateServiceNowIncidentState(ctx, config, ticketID, serviceNowStateCode(status))
}

// serviceNowStateCode maps a common status name to a ServiceNow incident state code;
// anything else is passed through, so a numeric state code works directly.
func serviceNowStateCode(status string) string {
	switch strings.ToLower(status) {
	case "new", "open":
		return "1"
	case "in progress", "in_progress", "acknowledged":
		return "2"
	case "on hold", "on_hold":
		return "3"
	case "resolved":
		return "6"
	case "closed":
		return "7"
	case "canceled", "cancelled":
		return "8"
	default:
		return status
	}
}
