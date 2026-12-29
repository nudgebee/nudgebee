package integrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func init() {
	core.RegisterIntegration(Site24x7Webhook{})
}

// Site24x7Webhook receives the alerts Site24x7 posts from its own Webhook
// integration (Admin → Third-Party Integrations → Webhooks, "Send Incident
// Parameters" and "Post as JSON" on). The body is fixed by Site24x7.
//
// A post states the monitor's whole current status, one of DOWN, TROUBLE, CRITICAL
// or UP, so each post is turned into the state it states. Nudgebee keeps two alerts
// per monitor: "down" (DOWN) and "threshold" (TROUBLE, CRITICAL). Each firing post
// fires its class and resolves the other, as Site24x7 ends one outage when the
// status changes to the other; UP resolves both. One alert per
// monitor would hide a host going down behind an open CPU event, because a repeat
// delivery updates only labels and priority; one per condition would leave events
// open, because a recovery closes on an exact fingerprint. See
// docs/site24x7-integration-spec.md.
//
// Verified against a live Site24x7 account (India DC, 2026-11-22):
//   - OUTAGE_TIME_UNIX_FORMAT is the same on a firing and its UP, for TROUBLE→UP and
//     DOWN→UP, and equals the reports API's outage_id.
//   - MONITOR_ID is a JSON number on TROUBLE/UP and a string on DOWN; it exceeds
//     2^53, so it is never decoded as a float. MONITOR_ID_IN_TEXT is always a string.
type Site24x7Webhook struct{}

const (
	IntegrationSite24x7Webhook = "site24x7_webhook"

	site24x7ClassDown      = "down"
	site24x7ClassThreshold = "threshold"

	// site24x7MaxDescription bounds the description, which reaches the event row,
	// its evidence card and the investigation prompt.
	site24x7MaxDescription = 4096
	site24x7MaxField       = 120
	site24x7MaxLabel       = 256
	site24x7MaxProcesses   = 5
)

func (m Site24x7Webhook) Name() string {
	return IntegrationSite24x7Webhook
}

func (m Site24x7Webhook) Category() core.IntegrationCategory {
	return core.IntegrationCategoryIncidentWebhook
}

// WebhookLabelHelp describes the labels mapSite24x7Event builds. Update it with the parser.
func (m Site24x7Webhook) WebhookLabelHelp() core.WebhookLabelHelp {
	return core.WebhookLabelHelp{
		Summary: "Each incident parameter below becomes a label under a fixed name.",
		Labels: []core.WebhookLabelSource{
			{Label: "s247_monitor_id", Source: "MONITOR_ID_IN_TEXT"},
			{Label: "s247_monitor_type", Source: "MONITORTYPE"},
			{Label: "s247_status", Source: "STATUS"},
			{Label: "s247_class", Source: "down for DOWN; threshold for TROUBLE and CRITICAL"},
			{Label: "s247_condition", Source: "ATTRIBUTE_NAMES"},
			{Label: "s247_reason", Source: "INCIDENT_REASON"},
			{Label: "s247_tags", Source: "TAGS, comma-separated"},
			{Label: "instance", Source: "the first IPv4 address; links the event to the VM"},
		},
		Notes: []string{
			"Map accounts on s247_tags (tag the monitors in Site24x7): one rule can list several values.",
			"Also set: s247_outage_id (OUTAGE_TIME_UNIX_FORMAT), s247_alarm_category (ALARM_CATEGORY), s247_group (MONITOR_GROUPNAME, when Site24x7 sends it), ip, and url (MONITORURL, when it is a web address).",
			"A repeat post's labels are merged into the open event's, latest value winning, so s247_status, s247_condition and s247_reason show the latest post.",
			"MONITORNAME is the event's subject, not a label; source_tool is always Site24x7.",
		},
	}
}

func (m Site24x7Webhook) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of Site24x7 Webhook",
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

func (m Site24x7Webhook) ValidateConfig(securityContext *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	return []error{}
}

func (m Site24x7Webhook) MergeEventWebhooks(sc *security.RequestContext, previous core.EventIncomingWebhook, new core.EventIncomingWebhook) (core.EventIncomingWebhook, error) {
	return new, nil
}

// SkipResolvedReplay: replay forces a delivery to "triggered", and a stored
// implied resolve (a TROUBLE post's resolve-down, a DOWN post's resolve-threshold)
// replayed that way would open a false event.
func (m Site24x7Webhook) SkipResolvedReplay() bool {
	return true
}

// ValidateWebhookPayload is the synchronous check run before a delivery is stored,
// so a webhook configured without incident parameters gets a 400 naming the field.
func (m Site24x7Webhook) ValidateWebhookPayload(webhookPayload string) error {
	if _, verr := parseSite24x7Payload(webhookPayload); verr != nil {
		return verr
	}
	return nil
}

type site24x7Attribute struct {
	Name      string
	Reason    string
	PollValue string
	Unit      string
}

type site24x7Process struct {
	Name     string
	Pid      string
	CPU      string
	MemoryMB string
}

type site24x7Payload struct {
	Status        string // upper case: DOWN, TROUBLE, CRITICAL, UP (or a status Site24x7 adds later)
	MonitorId     string
	MonitorName   string
	MonitorType   string
	MonitorURL    string
	OutageTime    string // epoch ms, as sent
	AlertTime     string // epoch ms, as sent
	Reason        string
	Condition     string // ATTRIBUTE_NAMES
	AlarmCategory string
	Group         string
	Tags          []string
	IPv4          []string
	DashboardLink string
	Failed        []site24x7Attribute
	TopByCPU      []site24x7Process
	TopByMemory   []site24x7Process
}

// site24x7Text reads a field Site24x7 may send as a string, a number or null. A
// number is kept as its literal text, so ids above 2^53 stay exact.
func site24x7Text(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return strings.TrimSpace(s)
	}
	if raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9') {
		return string(raw)
	}
	if bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("false")) {
		return string(raw)
	}
	return ""
}

// site24x7List reads an array of strings (or numbers), or a comma-separated string.
func site24x7List(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var out []string
	if raw[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil
		}
		for _, item := range items {
			if v := site24x7Text(item); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	for _, v := range strings.Split(site24x7Text(raw), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// site24x7Objects reads an array of objects; anything else is treated as absent, so
// an unexpected shape in an optional field never rejects the alert.
func site24x7Objects(raw json.RawMessage) []map[string]json.RawMessage {
	var items []map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &items) != nil {
		return nil
	}
	return items
}

func site24x7Processes(raw json.RawMessage) []site24x7Process {
	var out []site24x7Process
	for _, p := range site24x7Objects(raw) {
		if len(out) == site24x7MaxProcesses {
			break
		}
		// Only these four fields are read. "Command Line Arguments" and "Path" are
		// host-controlled text that can carry passwords, DSNs or tokens.
		proc := site24x7Process{
			Name:     site24x7Text(p["Process Name"]),
			Pid:      site24x7Text(p["Process Id"]),
			CPU:      site24x7Text(p["CPU Usage(%)"]),
			MemoryMB: site24x7Text(p["Memory Usage(MB)"]),
		}
		if proc.Name != "" {
			out = append(out, proc)
		}
	}
	return out
}

func parseSite24x7Payload(payload string) (site24x7Payload, *core.WebhookValidationError) {
	verr := &core.WebhookValidationError{}
	add := func(field, reason string) {
		verr.Items = append(verr.Items, core.WebhookValidationItemError{Index: -1, Field: field, Reason: reason})
	}

	trimmed := bytes.TrimSpace([]byte(payload))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		add("payload", `must be a JSON object: turn on "Post as JSON" in the Site24x7 webhook`)
		return site24x7Payload{}, verr
	}
	var f map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &f); err != nil {
		add("payload", "invalid JSON: "+err.Error())
		return site24x7Payload{}, verr
	}

	p := site24x7Payload{
		Status:        strings.ToUpper(site24x7Text(f["STATUS"])),
		MonitorId:     site24x7Text(f["MONITOR_ID_IN_TEXT"]),
		MonitorName:   site24x7Text(f["MONITORNAME"]),
		MonitorType:   strings.ToUpper(site24x7Text(f["MONITORTYPE"])),
		MonitorURL:    site24x7Text(f["MONITORURL"]),
		OutageTime:    site24x7Text(f["OUTAGE_TIME_UNIX_FORMAT"]),
		AlertTime:     site24x7Text(f["ALERT_TIME"]),
		Reason:        site24x7Text(f["INCIDENT_REASON"]),
		Condition:     site24x7Text(f["ATTRIBUTE_NAMES"]),
		AlarmCategory: site24x7Text(f["ALARM_CATEGORY"]),
		Group:         site24x7Text(f["MONITOR_GROUPNAME"]),
		Tags:          site24x7List(f["TAGS"]),
		IPv4:          site24x7List(f["IPv4"]),
		DashboardLink: site24x7Text(f["MONITOR_DASHBOARD_LINK"]),
		TopByCPU:      site24x7Processes(f["TOP_PROCESS_BY_CPU"]),
		TopByMemory:   site24x7Processes(f["TOP_PROCESS_BY_MEMORY"]),
	}
	if p.MonitorId == "" {
		// MONITOR_ID is a number on some posts and a string on others.
		p.MonitorId = site24x7Text(f["MONITOR_ID"])
	}
	// Host-supplied text reaches the title, subject and labels: strip control
	// characters and bound it, as the description is.
	p.MonitorId = site24x7Clean(p.MonitorId, 64)
	p.MonitorName = site24x7Clean(p.MonitorName, 200)
	p.MonitorType = site24x7Clean(p.MonitorType, 64)
	var ips []string
	for _, ip := range p.IPv4 {
		if net.ParseIP(ip) != nil {
			ips = append(ips, ip)
		}
	}
	p.IPv4 = ips
	if p.AlertTime == "" {
		p.AlertTime = site24x7Text(f["ct"])
	}
	for _, a := range site24x7Objects(f["FAILED_ATTRIBUTES"]) {
		attr := site24x7Attribute{
			Name:      site24x7Text(a["attributeName"]),
			Reason:    site24x7Text(a["reason"]),
			PollValue: site24x7Text(a["poll_value"]),
			Unit:      site24x7Text(a["unit"]),
		}
		if attr.Name != "" || attr.Reason != "" {
			p.Failed = append(p.Failed, attr)
		}
	}

	if p.Status == "" {
		add("STATUS", `is required: turn on "Send Incident Parameters" in the Site24x7 webhook`)
	}
	if p.MonitorId == "" {
		add("MONITOR_ID_IN_TEXT", "is required (or MONITOR_ID)")
	}
	if p.MonitorName == "" {
		add("MONITORNAME", "is required")
	}
	if len(verr.Items) > 0 {
		return site24x7Payload{}, verr
	}
	return p, nil
}

// site24x7EpochMillis reads an epoch-milliseconds field. Text dates (INCIDENT_TIME,
// *_ISO) are never parsed: the email path's 5h30m-early starts came from those.
func site24x7EpochMillis(v string) time.Time {
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}
	}
	t := time.UnixMilli(ms).UTC()
	if t.Year() < 2000 || t.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}
	}
	return t
}

// site24x7Clean strips control characters and bounds a host-supplied string.
func site24x7Clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return site24x7Bound(strings.TrimSpace(s), limit)
}

// site24x7Bound cuts s to at most limit bytes on a rune boundary. It keeps line
// breaks, so it is what bounds the assembled description.
func site24x7Bound(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// site24x7Host matches Site24x7's own hosts in each of its data centres.
var site24x7Host = regexp.MustCompile(`(^|\.)site24x7\.(com|eu|in|cn|net\.au|jp|ca|uk|ae|sa)$`)

// site24x7HostTypes are the monitor types whose subject is a machine.
var site24x7HostTypes = map[string]bool{
	"SERVER": true, "AGENTLESSSERVER": true, "VMWAREVM": true, "EC2INSTANCE": true,
}

func site24x7Priority(status string) event.EventPriority {
	if status == "TROUBLE" {
		return event.EventPriorityMedium
	}
	return event.EventPriorityHigh
}

func site24x7Fingerprint(integrationId, monitorId, class string) string {
	return "s247:" + integrationId + ":" + monitorId + "|" + class
}

// site24x7WebLink keeps a link only when it is a plain web address. With siteOnly
// it must also be https on a Site24x7 host (the monitor's dashboard link).
func site24x7WebLink(raw string, siteOnly bool) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if siteOnly {
		if u.Scheme != "https" || !site24x7Host.MatchString(strings.ToLower(u.Hostname())) {
			return ""
		}
		return raw
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	// A monitored URL can carry credentials or tokens; the label keeps only where it points.
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return site24x7Clean(u.String(), site24x7MaxLabel)
}

func site24x7Description(p site24x7Payload) string {
	reason := strings.TrimSuffix(p.Reason, " (Resolved)")
	var b strings.Builder
	b.WriteString(site24x7Clean(reason, 500))
	if len(p.Failed) > 0 {
		b.WriteString("\n\nFailed attributes:\n")
		for _, a := range p.Failed {
			line := "- " + site24x7Clean(a.Name, site24x7MaxField)
			if a.Reason != "" {
				line += ": " + site24x7Clean(a.Reason, site24x7MaxField)
			}
			if a.PollValue != "" {
				line += " (poll value " + site24x7Clean(a.PollValue, 32)
				if a.Unit != "" {
					line += " " + site24x7Clean(a.Unit, 16)
				}
				line += ")"
			}
			b.WriteString(line + "\n")
		}
	}
	if len(p.TopByCPU) > 0 || len(p.TopByMemory) > 0 {
		// Seen live: a CPU alert at 100% from two busy loops whose list topped out
		// at 0.75% and named neither loop. Say so, or the investigation trusts it.
		b.WriteString("\nProcess snapshot as reported by Site24x7. It may be taken at a different moment than the alert and can miss the process at fault.\n")
	}
	writeTable := func(title string, procs []site24x7Process) {
		if len(procs) == 0 {
			return
		}
		b.WriteString("\n" + title + ":\n\n| Process | PID | CPU % | Memory MB |\n|---|---|---|---|\n")
		for _, pr := range procs {
			cell := func(s string) string {
				return strings.ReplaceAll(site24x7Clean(s, site24x7MaxField), "|", "/")
			}
			b.WriteString("| " + cell(pr.Name) + " | " + cell(pr.Pid) + " | " + cell(pr.CPU) + " | " + cell(pr.MemoryMB) + " |\n")
		}
	}
	writeTable("Top processes by CPU", p.TopByCPU)
	writeTable("Top processes by memory", p.TopByMemory)
	// Every field above is already cleaned; only bound the whole, so its line
	// breaks (the list and the tables) survive.
	return site24x7Bound(strings.TrimSpace(b.String()), site24x7MaxDescription)
}

// mapSite24x7Event builds the delivery for one alert class of the monitor. status
// is the delivery's (firing or resolved); implied marks a resolve of the other class
// implied by a firing post rather than stated by an UP.
func mapSite24x7Event(integrationId, accountId string, p site24x7Payload, class string, status event.EventStatus, implied bool) core.EventIncomingWebhook {
	fingerprint := site24x7Fingerprint(integrationId, p.MonitorId, class)
	monitorType := p.MonitorType
	if monitorType == "" {
		monitorType = "MONITOR"
	}
	rule := "Site24x7 " + monitorType + " " + class

	reason := strings.TrimSuffix(p.Reason, " (Resolved)")
	title := p.MonitorName + " is " + strings.ToLower(p.Status)
	if reason != "" {
		// "Agent service for host is stopped since …, 7:52 pm IST." ends in a full stop.
		title = strings.TrimRight(site24x7Clean(reason, 200), ". ") + " on " + p.MonitorName
	}
	priority := site24x7Priority(p.Status)

	labels := map[string]string{
		"source_tool":            "Site24x7",
		"s247_monitor_id":        p.MonitorId,
		"s247_class":             class,
		"s247_status":            p.Status,
		"nb_skip_workload_match": "true",
	}
	putIfNotEmpty(labels, "s247_monitor_type", p.MonitorType)
	putIfNotEmpty(labels, "s247_outage_id", p.OutageTime)
	putIfNotEmpty(labels, "s247_condition", site24x7Clean(p.Condition, site24x7MaxLabel))
	putIfNotEmpty(labels, "s247_reason", site24x7Clean(reason, site24x7MaxLabel))
	putIfNotEmpty(labels, "s247_alarm_category", site24x7Clean(p.AlarmCategory, site24x7MaxLabel))
	putIfNotEmpty(labels, "s247_group", site24x7Clean(p.Group, site24x7MaxLabel))
	putIfNotEmpty(labels, "s247_tags", site24x7Clean(strings.Join(p.Tags, ","), site24x7MaxLabel))
	if len(p.IPv4) > 0 {
		// ResolveVMSubject links the event to the VM by the host of `instance`.
		labels["instance"] = p.IPv4[0]
		labels["ip"] = p.IPv4[0]
	}
	if !site24x7HostTypes[p.MonitorType] {
		putIfNotEmpty(labels, "url", site24x7WebLink(p.MonitorURL, false))
	}

	alertTime := site24x7EpochMillis(p.AlertTime)
	webhookId := "s247-" + fingerprint + "-" + p.OutageTime + "-" + strings.ToLower(p.Status) + "-" + p.AlertTime
	if implied {
		webhookId += "-implied"
	}
	dashboard := site24x7WebLink(p.DashboardLink, true)

	e := core.EventIncomingWebhook{
		AccountId:        accountId,
		WebhookId:        webhookId,
		EventType:        IntegrationSite24x7Webhook,
		EventId:          fingerprint,
		EventCreatedAt:   site24x7EpochMillis(p.OutageTime),
		EventUrl:         dashboard,
		EventStatus:      string(status),
		EventPriority:    string(priority),
		EventTitle:       title,
		EventDescription: site24x7Description(p),
		EventSubjectName: p.MonitorName,
		EventSubjectKind: "other",
		Investigation: core.EventIncomingWebhookInvestigation{
			// RuleName/RuleId become alertname and aggregation_key. They are fixed per
			// class, so a repeat never moves the event to another rule.
			RuleName:    rule,
			RuleId:      rule,
			RuleType:    IntegrationSite24x7Webhook,
			Fingerprint: fingerprint,
			Status:      status,
			Severity:    priority,
			SourceUrl:   dashboard,
			Labels:      labels,
			Annotations: map[string]string{},
		},
	}
	if site24x7HostTypes[p.MonitorType] {
		e.EventSubjectKind = "host"
	}
	if e.EventCreatedAt.IsZero() {
		e.EventCreatedAt = alertTime
	}
	if status == event.EventStatusResolved {
		// A fingerprint close only guards on starts_at <= ends_at, and an unset end
		// falls back to the delivery time. The post's own time keeps a delayed
		// TROUBLE from closing a newer DOWN.
		e.EventEndsAt = alertTime
	}
	// One firing is one outage. An implied resolve names no outage of the class it
	// ends, so it closes by fingerprint (with the starts_at guard) only. An outage
	// time that is not a plausible epoch would key every such firing alike.
	if !implied && !site24x7EpochMillis(p.OutageTime).IsZero() {
		e.FiringKey = p.OutageTime
	}
	return e
}

func (m Site24x7Webhook) ProcessEventWebook(sc *security.RequestContext, settings []core.IntegrationConfigValue, accountId, webhookPayloadString string) ([]core.EventIncomingWebhook, error) {
	integrationId, _ := core.GetSettingValue(settings, core.SyntheticIntegrationIdKey)
	if integrationId == "" {
		return nil, fmt.Errorf("%s: integration id missing from settings", IntegrationSite24x7Webhook)
	}
	p, verr := parseSite24x7Payload(webhookPayloadString)
	if verr != nil {
		return nil, verr
	}
	return site24x7Deliveries(integrationId, accountId, p)
}

// site24x7Deliveries turns one post into the state it states. The stated item comes
// first: the stored delivery row is built from item 0.
func site24x7Deliveries(integrationId, accountId string, p site24x7Payload) ([]core.EventIncomingWebhook, error) {
	firing, resolved := event.EventStatusFiring, event.EventStatusResolved
	switch p.Status {
	case "DOWN":
		// Site24x7 ends a TROUBLE outage when the monitor goes DOWN (its alarm
		// report shows the trouble ending at the down's start), so the threshold
		// event closes here too.
		return []core.EventIncomingWebhook{
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassDown, firing, false),
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassThreshold, resolved, true),
		}, nil
	case "TROUBLE", "CRITICAL":
		return []core.EventIncomingWebhook{
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassThreshold, firing, false),
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassDown, resolved, true),
		}, nil
	case "UP":
		return []core.EventIncomingWebhook{
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassThreshold, resolved, false),
			mapSite24x7Event(integrationId, accountId, p, site24x7ClassDown, resolved, false),
		}, nil
	default:
		return nil, fmt.Errorf("%w: Site24x7 status %q", core.ErrEventNotSupported, p.Status)
	}
}
