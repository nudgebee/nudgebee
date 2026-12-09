package integrations

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func init() {
	core.RegisterIntegration(ScienceLogicWebhook{})
}

// ScienceLogicWebhook receives ScienceLogic SL1 (Skylar One) events. SL1 posts them
// from a Run Book "Snippet" action that copies run-book variables (EM7_VALUES) into a
// flat body: one action on an Active Events automation policy sends status firing,
// one on a Cleared Events policy (which runs once per clear) sends status resolved.
// Identity is computed here from ids SL1 keeps stable, never from display names.
//
// Verified on SL1 12.3.14 through the REST API (/api/event, /api/cleared_event), not
// yet through a Run Book Snippet:
//   - event_id (%e) is the same on every repeat of an event (its counter rises) and
//     on its clear; the same alert firing again after a clear gets a new event_id.
//   - Two active events can share policy, entity and sub-entity; they fold into one
//     event here, and the first clear closes it.
//   - organization_id (%o) names the SL1 organization (one per customer of a service
//     provider); account mapping routes on it.
type ScienceLogicWebhook struct{}

const (
	IntegrationScienceLogicWebhook = "sciencelogic_webhook"

	// ScienceLogicMinSeverityKey drops firings below a severity before they become
	// events, because every new event starts an investigation. Resolves always pass.
	ScienceLogicMinSeverityKey     = "min_severity"
	scienceLogicDefaultMinSeverity = "minor"
)

// SL1 severities, as %s (0-4) and %S (HEALTHY..CRITICAL) carry them.
var scienceLogicSeverityByName = map[string]int{
	"healthy": 0, "notice": 1, "minor": 2, "major": 3, "critical": 4,
}

// An unresolved run-book variable reaches the body as its own literal ("%x"), and
// Python renders a missing value as "None".
var scienceLogicUnresolvedVariable = regexp.MustCompile(`^%[A-Za-z0-9_]+$`)

func (m ScienceLogicWebhook) Name() string {
	return IntegrationScienceLogicWebhook
}

func (m ScienceLogicWebhook) Category() core.IntegrationCategory {
	return core.IntegrationCategoryIncidentWebhook
}

// WebhookLabelHelp describes the labels mapScienceLogicEventToEvent builds. Update it with the parser.
func (m ScienceLogicWebhook) WebhookLabelHelp() core.WebhookLabelHelp {
	return core.WebhookLabelHelp{
		Summary: "Each body field below becomes a label under a fixed name.",
		Labels: []core.WebhookLabelSource{
			{Label: "sl1_organization_id", Source: "organization_id"},
			{Label: "sl1_organization", Source: "organization"},
			{Label: "sl1_device_id", Source: "entity_id, when entity_type is 1 (a device)"},
			{Label: "sl1_entity_type", Source: "entity_type"},
			{Label: "sl1_sub_entity", Source: "sub_entity_name"},
			{Label: "sl1_event_policy_id", Source: "policy_id"},
			{Label: "sl1_severity", Source: "severity (0-4) or severity_text"},
			{Label: "ip", Source: "ip"},
		},
		Notes: []string{
			"Map accounts on sl1_organization_id: it stays the same when an organization is renamed. One rule can list several organization ids.",
			"A run-book variable SL1 could not fill arrives as its literal (for example %x) or None and is treated as missing.",
			"status, policy_name, message and url are not labels; source_tool is always ScienceLogic SL1.",
		},
	}
}

func (m ScienceLogicWebhook) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of ScienceLogic SL1 Webhook",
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
			ScienceLogicMinSeverityKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Minimum severity",
				Description: "Events below this SL1 severity are ignored. Each event that is kept is investigated.",
				Default:     scienceLogicDefaultMinSeverity,
				Enum:        []any{"notice", "minor", "major", "critical"},
				Priority:    80,
			},
			"token": {
				Type:     core.ToolSchemaTypeString,
				Default:  "",
				Priority: 70,
			},
		},
	}
}

func (m ScienceLogicWebhook) ValidateConfig(securityContext *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	v, _ := core.GetSettingValue(integrationConfig, ScienceLogicMinSeverityKey)
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return []error{}
	}
	if level, ok := scienceLogicSeverityByName[v]; !ok || level == 0 {
		return []error{fmt.Errorf("%s must be one of notice, minor, major, critical", ScienceLogicMinSeverityKey)}
	}
	return []error{}
}

func (m ScienceLogicWebhook) MergeEventWebhooks(sc *security.RequestContext, previous core.EventIncomingWebhook, new core.EventIncomingWebhook) (core.EventIncomingWebhook, error) {
	return new, nil
}

// SkipResolvedReplay: replaying a clear would re-investigate it as a firing.
func (m ScienceLogicWebhook) SkipResolvedReplay() bool {
	return true
}

// ValidateWebhookPayload is the synchronous check run before a delivery is
// stored, so a Snippet with a missing variable gets a 400 naming it.
func (m ScienceLogicWebhook) ValidateWebhookPayload(webhookPayload string) error {
	if _, verr := parseScienceLogicPayload(webhookPayload); verr != nil {
		return verr
	}
	return nil
}

type scienceLogicPayload struct {
	Status           string `json:"status"`
	EventId          string `json:"event_id"`
	PolicyId         string `json:"policy_id"`
	PolicyName       string `json:"policy_name"`
	PolicyExternalId string `json:"policy_external_id"`
	OrganizationId   string `json:"organization_id"`
	Organization     string `json:"organization"`
	EntityType       string `json:"entity_type"`
	EntityId         string `json:"entity_id"`
	EntityName       string `json:"entity_name"`
	SubEntityId      string `json:"sub_entity_id"`
	SubEntityName    string `json:"sub_entity_name"`
	Ip               string `json:"ip"`
	Severity         string `json:"severity"`
	SeverityText     string `json:"severity_text"`
	Message          string `json:"message"`
	Url              string `json:"url"`
	Counter          string `json:"counter"`
	FirstSeen        string `json:"first_seen"`
	LastSeen         string `json:"last_seen"`
	ClearedAt        string `json:"cleared_at"`
	ClearedBy        string `json:"cleared_by"`

	// severity is 0-4, or -1 when neither severity nor severity_text was readable.
	severity int
}

func scienceLogicValue(v string) string {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "none") || strings.EqualFold(v, "null") || scienceLogicUnresolvedVariable.MatchString(v) {
		return ""
	}
	return v
}

// scienceLogicId treats SL1's "0" (no sub-entity) as missing.
func scienceLogicId(v string) string {
	if v == "0" {
		return ""
	}
	return v
}

func scienceLogicSeverity(numeric, text string) int {
	if n, err := strconv.Atoi(numeric); err == nil && n >= 0 && n <= 4 {
		return n
	}
	if n, ok := scienceLogicSeverityByName[strings.ToLower(text)]; ok {
		return n
	}
	return -1
}

func parseScienceLogicPayload(payload string) (scienceLogicPayload, *core.WebhookValidationError) {
	verr := &core.WebhookValidationError{}
	add := func(field, reason string) {
		verr.Items = append(verr.Items, core.WebhookValidationItemError{Index: -1, Field: field, Reason: reason})
	}

	trimmed := bytes.TrimSpace([]byte(payload))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		add("payload", "must be a JSON object")
		return scienceLogicPayload{}, verr
	}
	var p scienceLogicPayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		add("payload", "invalid JSON: "+err.Error())
		return scienceLogicPayload{}, verr
	}
	for _, f := range []*string{&p.Status, &p.EventId, &p.PolicyId, &p.PolicyName, &p.PolicyExternalId,
		&p.OrganizationId, &p.Organization, &p.EntityType, &p.EntityId, &p.EntityName, &p.SubEntityId,
		&p.SubEntityName, &p.Ip, &p.Severity, &p.SeverityText, &p.Message, &p.Url, &p.Counter,
		&p.FirstSeen, &p.LastSeen, &p.ClearedAt, &p.ClearedBy} {
		*f = scienceLogicValue(*f)
	}
	p.Status = strings.ToLower(p.Status)
	p.SubEntityId = scienceLogicId(p.SubEntityId)
	p.severity = scienceLogicSeverity(p.Severity, p.SeverityText)
	// %_event_policy_name is unverified inside a Snippet; a missing name must not
	// reject every event, so the policy id names the rule instead.
	if p.PolicyName == "" && p.PolicyId != "" {
		p.PolicyName = "SL1 event policy " + p.PolicyId
	}

	if p.Status != "firing" && p.Status != "resolved" {
		add("status", `must be "firing" (Active Events action) or "resolved" (Cleared Events action)`)
	}
	if p.PolicyId == "" {
		add("policy_id", "is required: %3")
	}
	if p.OrganizationId == "" {
		add("organization_id", "is required: %o")
	}
	if p.EntityId == "" && p.EntityName == "" {
		add("entity_id", "is required (or entity_name): %x")
	}
	// The url becomes the event's link in the UI, so only plain web links pass.
	if p.Url != "" {
		if u, err := url.Parse(p.Url); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("url", "must be an http or https URL")
		}
	}
	if len(verr.Items) > 0 {
		return scienceLogicPayload{}, verr
	}
	return p, nil
}

// mapScienceLogicSeverity maps SL1 severities onto event priorities. An unreadable
// severity is Medium, as for other webhooks.
func mapScienceLogicSeverity(severity int) event.EventPriority {
	switch severity {
	case 4, 3:
		return event.EventPriorityHigh
	case 2:
		return event.EventPriorityMedium
	case 1:
		return event.EventPriorityLow
	case 0:
		return event.EventPriorityInfo
	default:
		return event.EventPriorityMedium
	}
}

// scienceLogicMinSeverity is the configured floor, defaulting to minor.
func scienceLogicMinSeverity(settings []core.IntegrationConfigValue) int {
	v, _ := core.GetSettingValue(settings, ScienceLogicMinSeverityKey)
	if level, ok := scienceLogicSeverityByName[strings.ToLower(strings.TrimSpace(v))]; ok && level > 0 {
		return level
	}
	return scienceLogicSeverityByName[scienceLogicDefaultMinSeverity]
}

// scienceLogicFingerprint names one alert (event policy) on one entity, scoped to
// the integration so two SL1 systems never share an event. Entity ids are numbered
// per entity type, so the type is part of it. It is the EventId as well: a clear
// closes the alert's open row by it.
func scienceLogicFingerprint(integrationId string, p scienceLogicPayload) (fingerprint string, nameFallback bool) {
	entity := p.EntityType + ":" + p.EntityId
	if p.EntityId == "" {
		// A display name can be renamed, which would leave the old event open.
		entity = "name:" + p.EntityName
		nameFallback = true
	}
	// Without a sub-entity id, its name still tells one process, interface or
	// disk from another; dropping it would fold different problems into one event.
	sub := p.SubEntityId
	if sub == "" && p.SubEntityName != "" {
		sub = "name:" + p.SubEntityName
		nameFallback = true
	}
	return "sl1:" + integrationId + ":" + p.PolicyId + "|" + entity + "|" + sub, nameFallback
}

// scienceLogicStartTime reads first_seen when it is unix seconds. The format of
// date variables inside a Snippet is unverified, so anything else is ignored and the
// framework uses the delivery time.
func scienceLogicStartTime(firstSeen string) time.Time {
	sec, err := strconv.ParseInt(firstSeen, 10, 64)
	if err != nil {
		return time.Time{}
	}
	t := time.Unix(sec, 0).UTC()
	if t.Year() < 2000 || t.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}
	}
	return t
}

func mapScienceLogicEventToEvent(integrationId, accountId string, p scienceLogicPayload) core.EventIncomingWebhook {
	status := event.EventStatusFiring
	if p.Status == "resolved" {
		status = event.EventStatusResolved
	}
	priority := mapScienceLogicSeverity(p.severity)
	fingerprint, nameFallback := scienceLogicFingerprint(integrationId, p)

	title := p.PolicyName
	if p.EntityName != "" {
		title = p.PolicyName + " on " + p.EntityName
		if p.SubEntityName != "" {
			title += " / " + p.SubEntityName
		}
	}
	description := p.Message
	if description == "" {
		description = title
	}

	labels := map[string]string{"source_tool": "ScienceLogic SL1"}
	putIfNotEmpty(labels, "sl1_organization_id", p.OrganizationId)
	putIfNotEmpty(labels, "sl1_organization", p.Organization)
	putIfNotEmpty(labels, "sl1_entity_type", p.EntityType)
	putIfNotEmpty(labels, "sl1_entity_id", p.EntityId)
	if p.EntityType == "1" {
		putIfNotEmpty(labels, "sl1_device_id", p.EntityId)
	}
	putIfNotEmpty(labels, "sl1_sub_entity", p.SubEntityName)
	putIfNotEmpty(labels, "sl1_sub_entity_id", p.SubEntityId)
	putIfNotEmpty(labels, "sl1_event_id", p.EventId)
	putIfNotEmpty(labels, "sl1_event_policy_id", p.PolicyId)
	putIfNotEmpty(labels, "sl1_event_policy_external_id", p.PolicyExternalId)
	if p.severity >= 0 {
		labels["sl1_severity"] = strconv.Itoa(p.severity)
	}
	putIfNotEmpty(labels, "ip", p.Ip)
	if nameFallback {
		labels["sl1_identity"] = "name_fallback"
	}

	webhookEvent := core.EventIncomingWebhook{
		AccountId: accountId,
		WebhookId: "sl1-" + fingerprint + "-" + p.EventId + "-" + p.Status,
		EventType: IntegrationScienceLogicWebhook,
		EventId:   fingerprint,
		// One firing: SL1 keeps the event id across repeats and on the clear. A body
		// without it stays on the alert's one row.
		FiringKey:        p.EventId,
		EventCreatedAt:   scienceLogicStartTime(p.FirstSeen),
		EventUrl:         p.Url,
		EventStatus:      string(status),
		EventPriority:    string(priority),
		EventTitle:       title,
		EventDescription: description,
		Investigation: core.EventIncomingWebhookInvestigation{
			// RuleName/RuleId become alertname and aggregation_key; native rule
			// registration files the event policy under the event's own (mapped)
			// account, so this parser writes no event rule of its own.
			RuleName:    p.PolicyName,
			RuleId:      p.PolicyName,
			RuleType:    IntegrationScienceLogicWebhook,
			Fingerprint: fingerprint,
			Status:      status,
			Severity:    priority,
			SourceUrl:   p.Url,
			Labels:      labels,
			Annotations: map[string]string{},
		},
	}

	if p.EntityName != "" {
		webhookEvent.EventSubjectName = p.EntityName
		webhookEvent.EventSubjectKind = "other"
		if p.EntityType == "1" {
			webhookEvent.EventSubjectKind = "host"
		}
		// SL1 named the entity: keep it verbatim, and skip the K8s workload match,
		// which would otherwise try a device name as a pod name.
		labels["nb_skip_workload_match"] = "true"
	}
	return webhookEvent
}

func (m ScienceLogicWebhook) ProcessEventWebook(sc *security.RequestContext, settings []core.IntegrationConfigValue, accountId, webhookPayloadString string) ([]core.EventIncomingWebhook, error) {
	integrationId, _ := core.GetSettingValue(settings, core.SyntheticIntegrationIdKey)
	if integrationId == "" {
		return nil, errors.New("sciencelogic_webhook: integration id missing from settings")
	}
	p, verr := parseScienceLogicPayload(webhookPayloadString)
	if verr != nil {
		return nil, verr
	}
	// Healthy notices and firings below the floor are not alerts worth an
	// investigation. A clear always passes so an event that was kept can close.
	if p.Status == "firing" && p.severity >= 0 && (p.severity == 0 || p.severity < scienceLogicMinSeverity(settings)) {
		return nil, fmt.Errorf("%w: SL1 severity %d is below the configured minimum", core.ErrEventNotSupported, p.severity)
	}
	return []core.EventIncomingWebhook{mapScienceLogicEventToEvent(integrationId, accountId, p)}, nil
}
