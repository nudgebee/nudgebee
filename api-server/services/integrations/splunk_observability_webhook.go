package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"nudgebee/services/event"
	"nudgebee/services/eventrule"
	"nudgebee/services/integrations/core"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"sort"
	"strconv"
	"strings"
	"time"
)

func init() {
	core.RegisterIntegration(SplunkObservabilityWebhook{})
}

// SplunkObservabilityWebhook receives Splunk Observability Cloud (SignalFx)
// detector notifications, sent by a detector's Webhook notification with the
// default body (sf_schema 2). It is a separate type from splunk_webhook, which is
// Splunk Enterprise saved-search alerts: a different product with a different
// payload, kept apart for the same reason V934 split the two integration types.
//
// Identity:
//   - incidentId names one incident and is the same on its trigger and its clear,
//     so it is the EventId (finding_id) and a clear closes exactly that event.
//   - detectorId is the detector's stable id. It is the event_rules row's
//     external_rule_id, and part of the fingerprint with the rule and the
//     incident's dimensions, so each series of a detector keeps its own history.
//   - The event_rules row is keyed (as every row is) on its alert, the detector's
//     display name, which is also the event's aggregation_key so FindEventRuleID
//     resolves the event to it. SignalFx does not make detector names unique: two
//     detectors with the same name share one row, whose external_rule_id is the
//     last one to fire, and a renamed detector gets a new row while the old one
//     stays. A provider rule sync (syncableProviders["splunk"]) keys on the same
//     name, so it lands on the same row.
//
// The field names and status values come from Splunk's documentation, not from a
// captured delivery, so the parser is lenient where the docs disagree: the status
// is statusExtended, falling back to status, and timestamp may be an RFC 3339
// string or epoch milliseconds.
type SplunkObservabilityWebhook struct{}

const IntegrationSplunkObservabilityWebhook = "splunk_observability_webhook"

func (m SplunkObservabilityWebhook) Name() string {
	return IntegrationSplunkObservabilityWebhook
}

func (m SplunkObservabilityWebhook) Category() core.IntegrationCategory {
	return core.IntegrationCategoryIncidentWebhook
}

// WebhookLabelHelp describes the labels mapSplunkO11yToEvent builds. Update it with the parser.
func (m SplunkObservabilityWebhook) WebhookLabelHelp() core.WebhookLabelHelp {
	return core.WebhookLabelHelp{
		Summary: "Fixed fields of the detector notification, plus every dimension of the incident.",
		Labels: []core.WebhookLabelSource{
			{Label: "detector", Source: "detector"},
			{Label: "detector_id", Source: "detectorId"},
			{Label: "rule", Source: "rule"},
			{Label: "incident_id", Source: "incidentId"},
			{Label: "splunk_severity", Source: "severity"},
			{Label: "status_extended", Source: "statusExtended (or status)"},
			{Label: "<dimension>", Source: "each key of inputs.*.key, under its own name"},
		},
		Notes: []string{
			"A host or host.name dimension becomes the event's host.",
			"A dimension named like a fixed label above is overridden by the fixed label.",
		},
	}
}

func (m SplunkObservabilityWebhook) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of Splunk Observability Cloud Webhook",
				Default:     "",
				Priority:    100,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Account",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			"token": {
				Type:     core.ToolSchemaTypeString,
				Default:  "",
				Priority: 70,
			},
		},
	}
}

func (m SplunkObservabilityWebhook) ValidateConfig(securityContext *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	return []error{}
}

func (m SplunkObservabilityWebhook) MergeEventWebhooks(sc *security.RequestContext, previous core.EventIncomingWebhook, new core.EventIncomingWebhook) (core.EventIncomingWebhook, error) {
	return new, nil
}

// SkipResolvedReplay: replaying a clear or a stopped would re-investigate it as a firing.
func (m SplunkObservabilityWebhook) SkipResolvedReplay() bool {
	return true
}

// ValidateWebhookPayload is the synchronous check run before a delivery is
// stored, so a body without the fields an event needs gets a 400 naming them.
func (m SplunkObservabilityWebhook) ValidateWebhookPayload(webhookPayload string) error {
	if _, verr := parseSplunkO11yPayload(webhookPayload); verr != nil {
		return verr
	}
	return nil
}

type splunkO11yInput struct {
	Key map[string]any `json:"key"`
}

type splunkO11yPayload struct {
	DetectorId     string                     `json:"detectorId"`
	Detector       string                     `json:"detector"`
	DetectorUrl    string                     `json:"detectorUrl"`
	IncidentId     string                     `json:"incidentId"`
	Rule           string                     `json:"rule"`
	Severity       string                     `json:"severity"`
	Status         string                     `json:"status"`
	StatusExtended string                     `json:"statusExtended"`
	Description    string                     `json:"description"`
	MessageTitle   string                     `json:"messageTitle"`
	MessageBody    string                     `json:"messageBody"`
	Timestamp      json.RawMessage            `json:"timestamp"`
	Inputs         map[string]splunkO11yInput `json:"inputs"`

	// Derived by parseSplunkO11yPayload.
	status     event.EventStatus
	statusWord string
	time       time.Time
	dimensions map[string]string
}

// splunkO11yStatus maps a detector notification status onto an event status:
// anomalous is a trigger, ok and manually resolved are clears, and stopped (the
// detector was edited or deleted) ends the incident without a clear.
func splunkO11yStatus(status string) (event.EventStatus, bool) {
	switch status {
	case "anomalous":
		return event.EventStatusFiring, true
	case "ok", "manually resolved":
		return event.EventStatusResolved, true
	case "stopped":
		return event.EventStatusClosed, true
	default:
		return "", false
	}
}

// splunkO11yTime reads timestamp as an RFC 3339 string (the documented form) or
// as epoch milliseconds (as in some samples). Anything else is the zero time,
// which makes the framework use the delivery time.
func splunkO11yTime(raw json.RawMessage) time.Time {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
		raw = json.RawMessage(s)
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return time.Time{}
	}
	// Epoch seconds are 10 digits until 2286; anything longer is milliseconds.
	if n < 1e11 {
		return time.Unix(int64(n), 0).UTC()
	}
	return time.UnixMilli(int64(n)).UTC()
}

// splunkO11yDimensions merges the dimension keys of every input of the incident.
func splunkO11yDimensions(inputs map[string]splunkO11yInput) map[string]string {
	dims := map[string]string{}
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for k, v := range inputs[name].Key {
			if v == nil || strings.TrimSpace(k) == "" {
				continue
			}
			var s string
			switch val := v.(type) {
			case string:
				s = val
			default:
				b, err := json.Marshal(val)
				if err != nil {
					continue
				}
				s = string(b)
			}
			if s != "" && dims[k] == "" {
				dims[k] = s
			}
		}
	}
	return dims
}

func parseSplunkO11yPayload(payload string) (splunkO11yPayload, *core.WebhookValidationError) {
	verr := &core.WebhookValidationError{}
	add := func(field, reason string) {
		verr.Items = append(verr.Items, core.WebhookValidationItemError{Index: -1, Field: field, Reason: reason})
	}

	trimmed := bytes.TrimSpace([]byte(payload))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		add("payload", "must be a JSON object")
		return splunkO11yPayload{}, verr
	}
	var p splunkO11yPayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		add("payload", "invalid JSON: "+err.Error())
		return splunkO11yPayload{}, verr
	}
	for _, f := range []*string{&p.DetectorId, &p.Detector, &p.DetectorUrl, &p.IncidentId, &p.Rule, &p.Severity,
		&p.Status, &p.StatusExtended, &p.Description, &p.MessageTitle, &p.MessageBody} {
		*f = strings.TrimSpace(*f)
	}

	if p.DetectorId == "" {
		add("detectorId", "is required: the detector's id, sent in the default detector webhook body")
	}
	if p.IncidentId == "" {
		add("incidentId", "is required: the incident's id, the same on its trigger and its clear")
	}
	p.statusWord = strings.ToLower(p.StatusExtended)
	if p.statusWord == "" {
		p.statusWord = strings.ToLower(p.Status)
	}
	status, ok := splunkO11yStatus(p.statusWord)
	if !ok {
		add("status", `statusExtended (or status) must be "anomalous", "ok", "manually resolved" or "stopped"`)
	}
	if len(verr.Items) > 0 {
		return splunkO11yPayload{}, verr
	}
	p.status = status
	p.time = splunkO11yTime(p.Timestamp)
	p.dimensions = splunkO11yDimensions(p.Inputs)
	return p, nil
}

// mapSplunkO11ySeverity maps detector rule severities onto event priorities.
func mapSplunkO11ySeverity(severity string) event.EventPriority {
	switch strings.ToLower(severity) {
	case "critical", "major":
		return event.EventPriorityHigh
	case "minor", "warning":
		return event.EventPriorityMedium
	case "info":
		return event.EventPriorityInfo
	default:
		return event.EventPriorityLow
	}
}

// splunkO11yFingerprint names one series of one detector rule: the same on every
// incident with the same dimensions, so they share an occurrence history.
func splunkO11yFingerprint(p splunkO11yPayload) string {
	keys := make([]string, 0, len(p.dimensions))
	for k := range p.dimensions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{"splunk_observability", p.DetectorId, p.Rule}
	for _, k := range keys {
		parts = append(parts, k+"="+p.dimensions[k])
	}
	return core.CanonicalFingerprint(parts...)
}

// splunkO11yRuleName is the event's aggregation_key and the event_rules alert:
// the detector's name, or its id when the body carries no name.
func splunkO11yRuleName(p splunkO11yPayload) string {
	if p.Detector != "" {
		return p.Detector
	}
	return p.DetectorId
}

func mapSplunkO11yToEvent(accountId string, p splunkO11yPayload) core.EventIncomingWebhook {
	priority := mapSplunkO11ySeverity(p.Severity)
	ruleName := splunkO11yRuleName(p)

	title := p.MessageTitle
	if title == "" {
		title = ruleName
		if p.Rule != "" {
			title = ruleName + ": " + p.Rule
		}
	}
	description := p.MessageBody
	if description == "" {
		description = p.Description
	}

	labels := map[string]string{}
	for k, v := range p.dimensions {
		labels[k] = v
	}
	for k, v := range map[string]string{
		"detector":        p.Detector,
		"detector_id":     p.DetectorId,
		"rule":            p.Rule,
		"incident_id":     p.IncidentId,
		"splunk_severity": p.Severity,
		"status_extended": p.statusWord,
	} {
		if v != "" {
			labels[k] = v
		}
	}
	// With no detector name the key is the detector id, which no event_rules row
	// is written for; the flag keeps event-type registration from adding one.
	if p.Detector == "" {
		labels[event.LabelUnstableAggregationKey] = "true"
	}

	webhookEvent := core.EventIncomingWebhook{
		AccountId:        accountId,
		WebhookId:        "so-" + p.IncidentId + "-" + strings.ReplaceAll(p.statusWord, " ", "_"),
		EventType:        IntegrationSplunkObservabilityWebhook,
		EventId:          p.IncidentId,
		EventUrl:         p.DetectorUrl,
		EventStatus:      string(p.status),
		EventPriority:    string(priority),
		EventTitle:       title,
		EventDescription: description,
		Investigation: core.EventIncomingWebhookInvestigation{
			// RuleId becomes aggregation_key, which FindEventRuleID matches against
			// event_rules.alert: the same value splunkO11yEventRule writes.
			RuleName:    ruleName,
			RuleId:      ruleName,
			RuleType:    IntegrationSplunkObservabilityWebhook,
			Fingerprint: splunkO11yFingerprint(p),
			Status:      p.status,
			Severity:    priority,
			SourceUrl:   p.DetectorUrl,
			Labels:      labels,
			Annotations: map[string]string{},
		},
	}
	if p.status == event.EventStatusFiring {
		webhookEvent.EventCreatedAt = p.time
	} else {
		webhookEvent.EventEndsAt = p.time
	}

	host := p.dimensions["host"]
	if host == "" {
		host = p.dimensions["host.name"]
	}
	if host != "" {
		webhookEvent.EventSubjectName = host
		webhookEvent.EventSubjectKind = "host"
	}
	return webhookEvent
}

// splunkO11yEventRule is the event_rules upsert for a trigger, so the detector
// appears in rule management, muting and triage. One row per detector name,
// never per incident. Pure, so the shape can be asserted without the goroutine.
func splunkO11yEventRule(accountId string, p splunkO11yPayload, priority event.EventPriority) eventrule.EventConfig {
	severity := eventRuleSeverity(priority)
	return eventrule.EventConfig{
		Annotations: struct {
			Description string `json:"description"`
			Summary     string `json:"summary"`
			Runbook     string `json:"runbook"`
		}{
			Description: p.Description,
			Summary:     p.Detector,
		},
		Labels: struct {
			Severity string `json:"severity"`
		}{Severity: severity},
		Alert:     p.Detector,
		Duration:  "0",
		AccountID: accountId,
		Source:    IntegrationSplunkObservabilityWebhook,
		Category:  "alert",
		Severity:  severity,
		Enabled:   true,
		// SignalFx detectors are SignalFlow programs over metrics.
		AlertType:      "metric",
		ExternalRuleID: p.DetectorId,
		TriggerParams:  []map[string]any{},
		ActionParams:   []map[string]any{},
	}
}

// splunkO11yDetectorAuthored reports whether the detector was created from
// Nudgebee: its row (source splunk, external_rule_id the detector id) already
// lists it, and FindEventRuleID and mute resolve its events to that row, so the
// webhook writes no second one. A failed lookup writes the copy, as before.
func splunkO11yDetectorAuthored(sc *security.RequestContext, accountId, detectorId string) bool {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		sc.GetLogger().Warn("splunk_observability_webhook: database manager", "error", err)
		return false
	}
	authored, err := eventrule.HasRuleWithExternalID(sc.GetContext(), dbms.Db,
		sc.GetSecurityContext().GetTenantId(), accountId, "splunk", detectorId)
	if err != nil {
		sc.GetLogger().Warn("splunk_observability_webhook: authored detector lookup failed", "error", err, "detector_id", detectorId)
		return false
	}
	return authored
}

func (m SplunkObservabilityWebhook) ProcessEventWebook(sc *security.RequestContext, settings []core.IntegrationConfigValue, accountId, webhookPayloadString string) ([]core.EventIncomingWebhook, error) {
	p, verr := parseSplunkO11yPayload(webhookPayloadString)
	if verr != nil {
		return nil, verr
	}
	webhookEvent := mapSplunkO11yToEvent(accountId, p)

	// Skipped on a clear: the rule already exists from the trigger. Skipped with no
	// detector name, which leaves nothing readable to name the row. Async so a slow
	// write never delays the response.
	if p.status == event.EventStatusFiring && p.Detector != "" {
		rule := splunkO11yEventRule(accountId, p, mapSplunkO11ySeverity(p.Severity))
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			detachedSc := security.NewRequestContext(ctx, sc.GetSecurityContext(), sc.GetLogger(), sc.GetTracer(), sc.GetMeter())
			defer func() {
				if r := recover(); r != nil {
					detachedSc.GetLogger().Error("splunk_observability_webhook: panic in CreateEventRule goroutine", "panic", r)
				}
			}()
			if splunkO11yDetectorAuthored(detachedSc, accountId, p.DetectorId) {
				return
			}
			if _, err := eventrule.CreateEventRule(detachedSc, rule); err != nil {
				detachedSc.GetLogger().Error("splunk_observability_webhook: CreateEventRule failed", "error", err, "detector", p.Detector)
			}
		}()
	}
	return []core.EventIncomingWebhook{webhookEvent}, nil
}
