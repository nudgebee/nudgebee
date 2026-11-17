package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/service"
)

// The evidence types an author can pick, mirroring what api-server will build
// and the event page can draw.
const (
	EvidenceTypeMarkdown = "markdown"
	EvidenceTypeJson     = "json"
	EvidenceTypeTable    = "table"
	EvidenceTypeHtml     = "html"
)

// maxHtmlEvidenceBytes mirrors api-server's MaxHtmlEvidenceBytes, so an
// oversized card is refused here instead of after it crossed the wire.
const maxHtmlEvidenceBytes = 1 << 20

// EventsAddEvidenceTask appends evidences to an event that already exists.
//
// This is the counterpart to events.store, not a replacement for it:
//   - events.store CREATES an event (and, for an existing finding, deliberately
//     leaves its evidences alone — see InvestigateEvent's duplicate branch).
//   - events.add_evidence attaches output to an event that is already there,
//     which is what an automation triggered BY an event needs in order to put
//     its findings on that same event rather than splitting one incident
//     across two rows.
type EventsAddEvidenceTask struct{}

// GetName returns the unique name of the task.
func (t *EventsAddEvidenceTask) GetName() string {
	return "events.add_evidence"
}

// GetDescription returns a brief description of the task.
func (t *EventsAddEvidenceTask) GetDescription() string {
	return "Attach evidence to an existing Nudgebee event."
}

// GetDisplayName returns a human-readable name for the task.
func (t *EventsAddEvidenceTask) GetDisplayName() string {
	return "Add Event Evidence"
}

// buildAuthoredEvidence reads the per-type fields an author filled in.
//
// json_data and rows are declared as strings because that is what the form
// produces, but an automation written as YAML — or by Nubi — can just as
// naturally pass a real array or object, so those are re-encoded rather than
// rejected.
func buildAuthoredEvidence(params map[string]any) service.AuthoredEvidence {
	return service.AuthoredEvidence{
		Type:     stringParam(params["type"]),
		Title:    stringParam(params["title"]),
		Summary:  stringParam(params["summary"]),
		Severity: stringParam(params["severity"]),
		Content:  stringParam(params["content"]),
		JsonData: jsonParam(params["json_data"]),
		Headers:  stringsParam(params["headers"]),
		Rows:     jsonParam(params["rows"]),
		Group:    strings.TrimSpace(stringParam(params["group"])),
		Variant:  strings.TrimSpace(stringParam(params["variant"])),
	}
}

// The same bounds api-server enforces on the grouping fields.
const (
	maxEvidenceGroupLength   = 200
	maxEvidenceVariantLength = 40
)

// validateAuthoredEvidence is a cheap structural check run before any side
// effect. api-server's BuildAuthoredEvidence stays the authority on the card.
func validateAuthoredEvidence(evidence service.AuthoredEvidence) error {
	switch evidence.Severity {
	case "", "Info", "High", "Critical":
	default:
		return errors.New("severity must be one of: Info, High, Critical")
	}

	if utf8.RuneCountInString(evidence.Group) > maxEvidenceGroupLength {
		return fmt.Errorf("group is %d characters, over the %d limit", utf8.RuneCountInString(evidence.Group), maxEvidenceGroupLength)
	}
	if utf8.RuneCountInString(evidence.Variant) > maxEvidenceVariantLength {
		return fmt.Errorf("variant is %d characters, over the %d limit", utf8.RuneCountInString(evidence.Variant), maxEvidenceVariantLength)
	}
	if evidence.Variant != "" && evidence.Group == "" {
		return errors.New("variant names a choice within a group, so it needs a group")
	}

	switch evidence.Type {
	case EvidenceTypeMarkdown:
		if evidence.Content == "" {
			return errors.New("content is required for markdown evidence")
		}
	case EvidenceTypeJson:
		var parsed any
		if err := json.Unmarshal([]byte(evidence.JsonData), &parsed); err != nil {
			return fmt.Errorf("json_data is not valid JSON: %w", err)
		}
		switch value := parsed.(type) {
		case map[string]any:
			if len(value) == 0 {
				return errors.New("json_data must not be empty")
			}
		case []any:
			if len(value) == 0 {
				return errors.New("json_data must not be empty")
			}
		default:
			return errors.New("json_data must be a JSON object or array")
		}
	case EvidenceTypeTable:
		hasHeader := false
		for _, header := range evidence.Headers {
			if strings.TrimSpace(header) != "" {
				hasHeader = true
				break
			}
		}
		if !hasHeader {
			return errors.New("headers are required for table evidence")
		}
		var rows []any
		if err := json.Unmarshal([]byte(evidence.Rows), &rows); err != nil {
			return errors.New("rows must be a JSON array of arrays")
		}
		if len(rows) == 0 {
			return errors.New("rows must not be empty")
		}
		for i, row := range rows {
			if _, ok := row.([]any); !ok {
				return fmt.Errorf("row %d must be an array of cells", i+1)
			}
		}
	case EvidenceTypeHtml:
		if evidence.Content == "" {
			return errors.New("content is required for html evidence")
		}
		if len(evidence.Content) > maxHtmlEvidenceBytes {
			return fmt.Errorf("html evidence is %d bytes, over the %d byte limit", len(evidence.Content), maxHtmlEvidenceBytes)
		}
	default:
		return fmt.Errorf("type must be one of: %s, %s, %s, %s", EvidenceTypeMarkdown, EvidenceTypeJson, EvidenceTypeTable, EvidenceTypeHtml)
	}
	return nil
}

// ValidateAddEvidence runs the authored-card checks at save time, skipping a card
// with a templated field: only the run sees its resolved value.
func ValidateAddEvidence(params map[string]any) error {
	if stringParam(params["type"]) == "" || params["evidences"] != nil {
		return nil
	}
	for _, key := range []string{"type", "title", "summary", "severity", "content", "json_data", "headers", "rows", "group", "variant"} {
		if hasTemplate(params[key]) {
			return nil
		}
	}
	return validateAuthoredEvidence(buildAuthoredEvidence(params))
}

func hasTemplate(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, "{{") || strings.Contains(v, "{%")
	case []string:
		for _, item := range v {
			if hasTemplate(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasTemplate(item) {
				return true
			}
		}
	case map[string]any:
		for _, item := range v {
			if hasTemplate(item) {
				return true
			}
		}
	}
	return false
}

func stringParam(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func jsonParam(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func stringsParam(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		values := make([]string, 0, len(v))
		for _, item := range v {
			if text, ok := item.(string); ok {
				values = append(values, text)
			} else {
				values = append(values, fmt.Sprintf("%v", item))
			}
		}
		return values
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return []string{trimmed}
		}
	}
	return nil
}

// Execute runs the core logic of the task.
func (t *EventsAddEvidenceTask) Execute(taskCtx types.TaskContext, params map[string]any) (any, error) {
	eventId, _ := params["event_id"].(string)
	if eventId == "" {
		return nil, errors.New("event_id is required")
	}

	// Identity of the run doing the attaching, so the Investigate page can name
	// the automation behind each card it produced.
	source := service.EvidenceSourceWorkflow{
		WorkflowID:   taskCtx.GetWorkflowID(),
		WorkflowName: taskCtx.GetWorkflowName(),
		ExecutionID:  taskCtx.GetWorkflowRunID(),
		TaskID:       taskCtx.GetTaskID(),
	}

	raw, hasRaw := params["evidences"]
	if raw == nil {
		hasRaw = false
	}
	evidenceType := stringParam(params["type"])

	// Refused rather than silently preferring one: picking a type in the builder
	// clears a legacy `evidences` (the field declares depends_on), so both being
	// set means an automation written by hand, where quietly ignoring the fields
	// the author filled in would be the worse answer.
	if evidenceType != "" && hasRaw {
		return nil, errors.New("set either type or evidences, not both: remove evidences to use the evidence type fields")
	}

	if !hasRaw {
		if evidenceType == "" {
			return nil, errors.New("type is required")
		}
		evidence := buildAuthoredEvidence(params)
		if err := service.AddAuthoredEventEvidence(taskCtx.GetTenantID(), eventId, evidence, source); err != nil {
			taskCtx.GetLogger().Error("events.add_evidence: failed",
				"tenant", taskCtx.GetTenantID(), "event_id", eventId, "type", evidenceType, "error", err)
			return nil, err
		}
		taskCtx.GetLogger().Info("events.add_evidence: evidence attached",
			"event_id", eventId, "type", evidenceType, "count", 1)
		return map[string]any{"event_id": eventId, "added": 1}, nil
	}

	// Pre-built evidence objects, from automations written before the form
	// existed. Forwarded unchanged.
	var evidences []any
	switch v := raw.(type) {
	case []any:
		evidences = v
	case map[string]any:
		evidences = []any{v}
	default:
		return nil, errors.New("evidences must be an object or an array of objects")
	}
	if len(evidences) == 0 {
		return nil, errors.New("evidences must not be empty")
	}

	if err := service.AddEventEvidence(taskCtx.GetTenantID(), eventId, evidences, source); err != nil {
		taskCtx.GetLogger().Error("events.add_evidence: failed",
			"tenant", taskCtx.GetTenantID(), "event_id", eventId, "error", err)
		return nil, err
	}

	taskCtx.GetLogger().Info("events.add_evidence: evidence attached",
		"event_id", eventId, "count", len(evidences))
	return map[string]any{"event_id": eventId, "added": len(evidences)}, nil
}

// InputSchema returns the schema for the task's expected parameters.
//
// Only the evidence types the event page can actually draw are offered. The
// fields each type takes appear once that type is picked, and api-server
// rejects a type it cannot display — replacing a single free-text box whose
// undocumented shape decided, silently, whether a card ever appeared.
func (t *EventsAddEvidenceTask) InputSchema() *types.Schema {
	properties := authoredEvidenceProperties()
	properties["event_id"] = types.Property{
		Type:        types.PropertyTypeString,
		Description: "Id of the event to attach evidence to. For an event-triggered workflow this is {{ Inputs.event.id }}.",
		Required:    true,
		Order:       1,
	}
	// Superseded by the fields above, which let api-server build the card.
	// Hidden rather than removed: automations authored before them still
	// send it, and their evidence objects are forwarded unchanged.
	//
	// depends_on is what lets an author move such a step onto the new
	// fields: the builder drops a dependent field when its controlling
	// field changes, so picking a type clears the array that would
	// otherwise keep winning, invisibly, over everything they fill in.
	properties["evidences"] = types.Property{
		Type:        types.PropertyTypeArray,
		Description: "Deprecated. Pre-built evidence objects, forwarded as-is.",
		Required:    false,
		Hidden:      true,
		DependsOn:   []string{"type"},
		Order:       10,
	}
	return &types.Schema{Properties: properties}
}

// authoredEvidenceProperties are the fields of one authored evidence card: the
// type an author picks plus the fields that type takes. Shared with
// events.store's evidences list so both forms stay the same.
func authoredEvidenceProperties() map[string]types.Property {
	return map[string]types.Property{
		"type": {
			Type:        types.PropertyTypeString,
			Title:       "Evidence Type",
			Description: "How the evidence is displayed on the event.",
			// Neither required nor defaulted, and both for the same reason:
			// Schema.Validate runs on every save, the builder stamps defaults
			// onto a step as soon as it is opened, and an automation written
			// before this form existed carries `evidences` instead. Either
			// would turn opening such a step into a save it cannot pass.
			Required: false,
			Options:  []string{EvidenceTypeMarkdown, EvidenceTypeJson, EvidenceTypeTable, EvidenceTypeHtml},
			Order:    2,
		},
		"title": {
			Type:        types.PropertyTypeString,
			Description: "Heading shown on the card.",
			Order:       3,
		},
		"summary": {
			Type:        types.PropertyTypeString,
			Description: "One-line highlight shown above the card, and included in the event's insights. Leave blank for none.",
			Order:       4,
		},
		"severity": {
			Type:        types.PropertyTypeString,
			Description: "Severity of the highlight. Only applies when a summary is set.",
			Options:     []string{"Info", "High", "Critical"},
			Order:       5,
			VisibleWhen: &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeMarkdown, EvidenceTypeJson, EvidenceTypeTable, EvidenceTypeHtml}},
		},
		"content": {
			Type:    types.PropertyTypeString,
			SubType: "textarea",
			// html is display-only, and the description says so: the RCA prompt
			// and notifications skip it, so an author who reaches for it for a
			// finding would otherwise hide that finding from both without knowing.
			Description: "Body of the card. For markdown, markdown text. For html, a whole HTML document such as an alert email, shown as sent in a locked frame (no scripts, no outside images, up to 1 MiB); " +
				"html is for people only and is not read by AI analysis or notifications. Values from earlier steps can be used, e.g. {{ Tasks.my_step.output.summary }}.",
			Order:        9,
			VisibleWhen:  &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeMarkdown, EvidenceTypeHtml}},
			RequiredWhen: &types.RequiredWhen{Field: "type", Value: []string{EvidenceTypeMarkdown, EvidenceTypeHtml}},
		},
		"group": {
			Type: types.PropertyTypeString,
			Description: "Optional. Cards this automation writes with the same group on one event are views of the same thing, such as an alert email as a summary and as sent; " +
				"the event page shows them as one card with a switch. Leave blank for a card of its own. Up to 200 characters.",
			Order:       11,
			VisibleWhen: &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeMarkdown, EvidenceTypeJson, EvidenceTypeTable, EvidenceTypeHtml}},
		},
		"variant": {
			Type:        types.PropertyTypeString,
			Description: "Optional. This card's label on the group's switch, such as Summary or Original. Defaults to the card's title. Needs a group. Up to 40 characters.",
			Order:       12,
			VisibleWhen: &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeMarkdown, EvidenceTypeJson, EvidenceTypeTable, EvidenceTypeHtml}},
		},
		"json_data": {
			Type:         types.PropertyTypeString,
			Title:        "JSON",
			SubType:      "json",
			Description:  "A JSON object or array, shown as a key/value table.",
			Order:        6,
			VisibleWhen:  &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeJson}},
			RequiredWhen: &types.RequiredWhen{Field: "type", Value: []string{EvidenceTypeJson}},
			Examples: []types.PropertyExample{
				{Label: `{"replicas": 3, "image": "api:1.4.2"}`, Value: `{"replicas": 3, "image": "api:1.4.2"}`, Note: "Each key becomes a row."},
			},
		},
		"headers": {
			Type:         types.PropertyTypeArray,
			Description:  "Column names, in order.",
			Order:        7,
			VisibleWhen:  &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeTable}},
			RequiredWhen: &types.RequiredWhen{Field: "type", Value: []string{EvidenceTypeTable}},
		},
		"rows": {
			Type:         types.PropertyTypeString,
			SubType:      "json",
			Description:  "Rows as a JSON array of arrays — one inner array per row, cells in the same order as the columns.",
			Order:        8,
			VisibleWhen:  &types.VisibleWhen{Field: "type", Value: []string{EvidenceTypeTable}},
			RequiredWhen: &types.RequiredWhen{Field: "type", Value: []string{EvidenceTypeTable}},
			Examples: []types.PropertyExample{
				{Label: `[["api-7f9", "CrashLoopBackOff"]]`, Value: `[["api-7f9", "CrashLoopBackOff"]]`, Note: "One inner array per row."},
			},
		},
	}
}

// OutputSchema returns the schema for the task's output.
func (t *EventsAddEvidenceTask) OutputSchema() *types.Schema {
	return &types.Schema{
		Properties: map[string]types.Property{
			"event_id": {
				Type:        types.PropertyTypeString,
				Description: "Id of the event that was updated.",
				Required:    true,
			},
			"added": {
				Type:        types.PropertyTypeNumber,
				Description: "Number of evidences appended.",
				Required:    true,
			},
		},
	}
}
