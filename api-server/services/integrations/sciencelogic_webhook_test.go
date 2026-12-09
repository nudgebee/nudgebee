package integrations

import (
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Values below are from real events on an SL1 12.3.14 trial (2026-11-02), read
// through /api/event and /api/cleared_event: event 941756 "CPU usage has exceeded
// the threshold 70%" on device 1294 (FL1-Linux-02) from event policy 1229, cleared
// later under the same event id. Fields the REST record does not carry (the
// organization's name, sub-entity ids) are illustrative.
const sl1TestIntegrationId = "3408d22c-70ce-4c38-baa7-baf18b51566b"

func sl1Body(overrides map[string]string) string {
	body := map[string]string{
		"status":          "firing",
		"event_id":        "941756",
		"policy_id":       "1229",
		"policy_name":     "Linux SSH: CPU utilization has Exceeded Threshold",
		"organization_id": "4",
		"organization":    "Trial Organization",
		"entity_type":     "1",
		"entity_id":       "1294",
		"entity_name":     "FL1-Linux-02",
		"sub_entity_id":   "0",
		"sub_entity_name": "",
		"ip":              "172.31.75.58",
		"severity":        "4",
		"severity_text":   "Critical",
		"message":         "Linux SSH: CPU usage has exceeded the threshold 70%. Current value is 93.77%.",
		"url":             "https://sl-trial.sciencelogic.net/em7/index.em7?exec=events",
		"counter":         "2",
		"first_seen":      "1793642408",
		"last_seen":       "1793642708",
	}
	for k, v := range overrides {
		if v == "<omit>" {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	b, _ := json.Marshal(body)
	return string(b)
}

func sl1Settings(extra ...core.IntegrationConfigValue) []core.IntegrationConfigValue {
	return append([]core.IntegrationConfigValue{{Name: core.SyntheticIntegrationIdKey, Value: sl1TestIntegrationId}}, extra...)
}

func mustParseSL1(t *testing.T, body string) scienceLogicPayload {
	t.Helper()
	p, verr := parseScienceLogicPayload(body)
	require.Nil(t, verr)
	return p
}

func processSL1(settings []core.IntegrationConfigValue, body string) ([]core.EventIncomingWebhook, error) {
	sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	return ScienceLogicWebhook{}.ProcessEventWebook(sc, settings, "acct-1", body)
}

func parseSL1(t *testing.T, body string) core.EventIncomingWebhook {
	t.Helper()
	events, err := processSL1(sl1Settings(), body)
	require.NoError(t, err)
	require.Len(t, events, 1)
	return events[0]
}

func TestScienceLogicWebhook_FiringAndClearShareIdentity(t *testing.T) {
	firing := parseSL1(t, sl1Body(nil))
	cleared := parseSL1(t, sl1Body(map[string]string{"status": "resolved", "cleared_at": "1793643611"}))

	wantFingerprint := "sl1:" + sl1TestIntegrationId + ":1229|1:1294|"
	assert.Equal(t, wantFingerprint, firing.EventId)
	assert.Equal(t, wantFingerprint, firing.Investigation.Fingerprint)
	assert.Equal(t, firing.EventId, cleared.EventId, "the clear closes the alert's row by fingerprint")
	assert.Equal(t, "941756", firing.FiringKey)
	assert.Equal(t, firing.FiringKey, cleared.FiringKey, "the clear belongs to the firing it ends")

	assert.Equal(t, string(event.EventStatusFiring), firing.EventStatus)
	assert.Equal(t, string(event.EventStatusResolved), cleared.EventStatus)
	assert.Equal(t, string(event.EventPriorityHigh), firing.EventPriority)
	assert.Equal(t, "Linux SSH: CPU utilization has Exceeded Threshold on FL1-Linux-02", firing.EventTitle)
	assert.Contains(t, firing.EventDescription, "93.77%")
	assert.Equal(t, "FL1-Linux-02", firing.EventSubjectName)
	assert.Equal(t, "host", firing.EventSubjectKind)
	assert.Equal(t, time.Unix(1793642408, 0).UTC(), firing.EventCreatedAt)
	assert.Equal(t, "Linux SSH: CPU utilization has Exceeded Threshold", firing.Investigation.RuleName)
	assert.Equal(t, IntegrationScienceLogicWebhook, firing.EventType)
	assert.NotEqual(t, firing.WebhookId, cleared.WebhookId)

	labels := firing.Investigation.Labels
	assert.Equal(t, "ScienceLogic SL1", labels["source_tool"])
	assert.Equal(t, "4", labels["sl1_organization_id"])
	assert.Equal(t, "Trial Organization", labels["sl1_organization"])
	assert.Equal(t, "1294", labels["sl1_device_id"])
	assert.Equal(t, "1294", labels["sl1_entity_id"])
	assert.Equal(t, "1229", labels["sl1_event_policy_id"])
	assert.Equal(t, "4", labels["sl1_severity"])
	assert.Equal(t, "172.31.75.58", labels["ip"])
	assert.Equal(t, "true", labels["nb_skip_workload_match"])
	assert.NotContains(t, labels, "sl1_sub_entity_id", "sub_entity_id 0 means no sub-entity")
	assert.NotContains(t, labels, "sl1_identity")
}

// Two active SL1 events (603333 and 603334 on the trial) carry the same device,
// policy and sub-entity under different ids. They fold into one event: the
// fingerprint is the same, only the firing key differs. The framework keeps the
// first firing's row open, and the first clear closes it (a known limitation).
func TestScienceLogicWebhook_DuplicateRowsShareAFingerprint(t *testing.T) {
	process := map[string]string{
		"policy_id": "1291", "policy_name": "Poller: Illicit process running", "severity": "3",
		"sub_entity_id": "17", "sub_entity_name": "malicious_process_2",
		"message": "Illicit process running: malicious_process_2",
	}
	with := func(id string) map[string]string {
		m := map[string]string{"event_id": id}
		for k, v := range process {
			m[k] = v
		}
		return m
	}
	a := parseSL1(t, sl1Body(with("603333")))
	b := parseSL1(t, sl1Body(with("603334")))
	assert.Equal(t, a.EventId, b.EventId)
	assert.NotEqual(t, a.FiringKey, b.FiringKey)
	assert.Equal(t, "Poller: Illicit process running on FL1-Linux-02 / malicious_process_2", a.EventTitle)
	assert.Equal(t, "17", a.Investigation.Labels["sl1_sub_entity_id"])
}

func TestScienceLogicWebhook_SamePolicyOnTwoSubEntitiesIsTwoAlerts(t *testing.T) {
	one := parseSL1(t, sl1Body(map[string]string{"sub_entity_id": "17", "sub_entity_name": "malicious_process_2"}))
	two := parseSL1(t, sl1Body(map[string]string{"sub_entity_id": "18", "sub_entity_name": "malicious_process_3"}))
	assert.NotEqual(t, one.EventId, two.EventId)
}

// Entity ids are numbered per entity type, so device 7 and business service 7 are
// different alerts.
func TestScienceLogicWebhook_EntityTypeIsPartOfIdentity(t *testing.T) {
	device := parseSL1(t, sl1Body(map[string]string{"entity_id": "7"}))
	service := parseSL1(t, sl1Body(map[string]string{"entity_type": "4", "entity_id": "7", "entity_name": "eCommerce"}))
	assert.NotEqual(t, device.EventId, service.EventId)
	assert.Equal(t, "other", service.EventSubjectKind)
	assert.NotContains(t, service.Investigation.Labels, "sl1_device_id", "only a device id links to device metrics")
	assert.Equal(t, "7", service.Investigation.Labels["sl1_entity_id"])
}

// Event 941767 on the trial ("Aggregate Service Health is Critical" on the business
// service "Environments") has no aligned device. With no entity id the display name
// is the identity, marked so a renamed service can be recognised.
func TestScienceLogicWebhook_NameFallbackWithoutEntityId(t *testing.T) {
	e := parseSL1(t, sl1Body(map[string]string{
		"event_id": "941767", "policy_id": "149", "policy_name": "Aggregate Service Health is Critical",
		"entity_type": "<omit>", "entity_id": "<omit>", "entity_name": "Environments", "ip": "<omit>",
		"message": "Aggregate Service Health is Critical",
	}))
	assert.Equal(t, "sl1:"+sl1TestIntegrationId+":149|name:Environments|", e.EventId)
	assert.Equal(t, "name_fallback", e.Investigation.Labels["sl1_identity"])
	assert.Equal(t, "other", e.EventSubjectKind)
}

func TestScienceLogicWebhook_PolicyNameFallsBackToPolicyId(t *testing.T) {
	e := parseSL1(t, sl1Body(map[string]string{"policy_name": "%_event_policy_name"}))
	assert.Equal(t, "SL1 event policy 1229", e.Investigation.RuleName)
	assert.Equal(t, "SL1 event policy 1229 on FL1-Linux-02", e.EventTitle)
}

func TestScienceLogicWebhook_UnresolvedVariablesAreMissing(t *testing.T) {
	p := mustParseSL1(t, sl1Body(map[string]string{"entity_id": "%x", "ip": "None", "sub_entity_name": "%Y", "organization": "null"}))
	assert.Empty(t, p.EntityId)
	assert.Empty(t, p.Ip)
	assert.Empty(t, p.SubEntityName)
	assert.Empty(t, p.Organization)
	assert.Equal(t, "FL1-Linux-02", p.EntityName, "entity_name still identifies it")
}

func TestScienceLogicWebhook_RejectsBodiesMissingRequiredFields(t *testing.T) {
	cases := map[string]map[string]string{
		"status":          {"status": "triggered"},
		"policy_id":       {"policy_id": "<omit>"},
		"organization_id": {"organization_id": "None"},
		"entity_id":       {"entity_id": "<omit>", "entity_name": "<omit>"},
		"url":             {"url": "javascript:alert(1)"},
	}
	for field, overrides := range cases {
		t.Run(field, func(t *testing.T) {
			err := ScienceLogicWebhook{}.ValidateWebhookPayload(sl1Body(overrides))
			require.Error(t, err)
			var verr *core.WebhookValidationError
			require.True(t, errors.As(err, &verr))
			require.Len(t, verr.Items, 1)
			assert.Equal(t, field, verr.Items[0].Field)
		})
	}
	assert.Error(t, ScienceLogicWebhook{}.ValidateWebhookPayload(`[]`))
	assert.Error(t, ScienceLogicWebhook{}.ValidateWebhookPayload(`{not json`))
}

func TestScienceLogicWebhook_SeverityMapping(t *testing.T) {
	cases := []struct {
		severity, text string
		want           event.EventPriority
	}{
		{"4", "", event.EventPriorityHigh},
		{"3", "", event.EventPriorityHigh},
		{"2", "", event.EventPriorityMedium},
		{"", "MAJOR", event.EventPriorityHigh},
		{"", "", event.EventPriorityMedium},
	}
	for _, c := range cases {
		e := parseSL1(t, sl1Body(map[string]string{"severity": c.severity, "severity_text": c.text}))
		assert.Equal(t, string(c.want), e.EventPriority, "severity %q text %q", c.severity, c.text)
	}
}

// Every new event starts an investigation, so healthy notices and firings below the
// configured floor are skipped; their clears still pass so a kept event can close.
func TestScienceLogicWebhook_SkipsFiringsBelowTheFloor(t *testing.T) {
	_, err := processSL1(sl1Settings(), sl1Body(map[string]string{"severity": "0", "message": "Process outage ended"}))
	assert.True(t, errors.Is(err, core.ErrEventNotSupported), "healthy is never an alert")

	_, err = processSL1(sl1Settings(), sl1Body(map[string]string{"severity": "1"}))
	assert.True(t, errors.Is(err, core.ErrEventNotSupported), "notice is below the default floor (minor)")

	events, err := processSL1(sl1Settings(), sl1Body(map[string]string{"severity": "2"}))
	require.NoError(t, err)
	assert.Len(t, events, 1)

	major := sl1Settings(core.IntegrationConfigValue{Name: ScienceLogicMinSeverityKey, Value: "major"})
	_, err = processSL1(major, sl1Body(map[string]string{"severity": "2"}))
	assert.True(t, errors.Is(err, core.ErrEventNotSupported))

	notice := sl1Settings(core.IntegrationConfigValue{Name: ScienceLogicMinSeverityKey, Value: "notice"})
	events, err = processSL1(notice, sl1Body(map[string]string{"severity": "1"}))
	require.NoError(t, err)
	assert.Equal(t, string(event.EventPriorityLow), events[0].EventPriority)

	events, err = processSL1(sl1Settings(), sl1Body(map[string]string{"status": "resolved", "severity": "0"}))
	require.NoError(t, err, "a clear always passes")
	assert.Len(t, events, 1)

	events, err = processSL1(sl1Settings(), sl1Body(map[string]string{"severity": "", "severity_text": ""}))
	require.NoError(t, err, "an unreadable severity is not dropped")
	assert.Len(t, events, 1)
}

func TestScienceLogicWebhook_ValidateConfigMinSeverity(t *testing.T) {
	ok := []core.IntegrationConfigValue{{Name: ScienceLogicMinSeverityKey, Value: "major"}}
	assert.Empty(t, ScienceLogicWebhook{}.ValidateConfig(nil, ok, ""))
	assert.Empty(t, ScienceLogicWebhook{}.ValidateConfig(nil, nil, ""))
	for _, bad := range []string{"healthy", "urgent"} {
		cfg := []core.IntegrationConfigValue{{Name: ScienceLogicMinSeverityKey, Value: bad}}
		assert.NotEmpty(t, ScienceLogicWebhook{}.ValidateConfig(nil, cfg, ""), bad)
	}
}

func TestScienceLogicWebhook_StartTimeOnlyFromUnixSeconds(t *testing.T) {
	assert.True(t, parseSL1(t, sl1Body(map[string]string{"first_seen": "2026-11-02 18:00:08"})).EventCreatedAt.IsZero())
	assert.True(t, parseSL1(t, sl1Body(map[string]string{"first_seen": "42"})).EventCreatedAt.IsZero())
	assert.True(t, parseSL1(t, sl1Body(map[string]string{"first_seen": "<omit>"})).EventCreatedAt.IsZero())
}

// One SL1 serves many customers (organizations). The existing account mapping
// routes each event on sl1_organization_id; an organization with no rule keeps the
// integration's account.
func TestScienceLogicWebhook_AccountMappingRoutesOnOrganization(t *testing.T) {
	mapping := `{"rules":[{"match":{"sl1_organization_id":["4","9"]},"accountId":"acct-customer-a"},` +
		`{"match":{"sl1_organization_id":"12"},"accountId":"acct-customer-b"}]}`
	settings := sl1Settings(core.IntegrationConfigValue{Name: "account_mapping", Value: mapping})
	parsed := core.ParseAccountMapping(settings, slog.Default())
	require.False(t, parsed.IsEmpty())

	route := func(org string) string {
		events, err := processSL1(settings, sl1Body(map[string]string{"organization_id": org}))
		require.NoError(t, err)
		return core.ApplyAccountMapping(events[0].AccountId, events[0].Investigation.Labels, parsed)
	}
	assert.Equal(t, "acct-customer-a", route("4"))
	assert.Equal(t, "acct-customer-a", route("9"))
	assert.Equal(t, "acct-customer-b", route("12"))
	assert.Equal(t, "acct-1", route("77"), "an unmapped organization keeps the integration's account")
}

// Seen with real SL1 alerts delivered without %y: two processes on one device under
// one policy must stay two alerts, keyed by the sub-entity's name.
func TestScienceLogicWebhook_SubEntityNameWhenIdMissing(t *testing.T) {
	one := parseSL1(t, sl1Body(map[string]string{"sub_entity_id": "<omit>", "sub_entity_name": "malicious_process_1"}))
	two := parseSL1(t, sl1Body(map[string]string{"sub_entity_id": "<omit>", "sub_entity_name": "malicious_process_2"}))
	assert.NotEqual(t, one.EventId, two.EventId)
	assert.Equal(t, "sl1:"+sl1TestIntegrationId+":1229|1:1294|name:malicious_process_1", one.EventId)
	assert.Equal(t, "name_fallback", one.Investigation.Labels["sl1_identity"])

	withID := parseSL1(t, sl1Body(map[string]string{"sub_entity_id": "17", "sub_entity_name": "malicious_process_1"}))
	assert.Equal(t, "sl1:"+sl1TestIntegrationId+":1229|1:1294|17", withID.EventId, "the id wins when SL1 sends it")
	assert.NotContains(t, withID.Investigation.Labels, "sl1_identity")
}
