package integrations

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splunkO11yDocBody is the default detector webhook body (sf_schema 2) as Splunk's
// documentation shows it, with an RFC 3339 timestamp. Not captured from a live
// detector: diff it against a real "Send test notification" delivery.
const splunkO11yDocBody = `{
	"sf_schema": 2,
	"detector": "CPU detector",
	"detectorId": "ABCDEFGHIJK",
	"detectorUrl": "https://app.us1.signalfx.com/#/detector/ABCDEFGHIJK/edit?incidentId=BCDEFGHIJKL&is=anomalous",
	"incidentId": "BCDEFGHIJKL",
	"eventType": "EFGHIJKLMNO",
	"rule": "Running high",
	"severity": "Critical",
	"description": "The value of cpu.utilization is above 90.",
	"messageTitle": "Critical Alert: CPU detector (Running high)",
	"messageBody": "Rule \"Running high\" in detector \"CPU detector\" triggered at Tue, 24 Sep 2019 16:35:02 GMT.",
	"status": "anomalous",
	"statusExtended": "anomalous",
	"timestamp": "2019-09-24T16:35:02Z",
	"imageUrl": "https://example.com/chart.png",
	"inputs": {
		"_S2": {"value": "95.2", "fragment": "data('cpu.utilization').publish(label='A')", "key": {"host": "host-1", "sf_metric": "cpu.utilization"}}
	}
}`

// splunkO11yBody is splunkO11yDocBody with fields replaced; a nil value removes it.
func splunkO11yBody(t *testing.T, overrides map[string]any) string {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(splunkO11yDocBody), &body))
	for k, v := range overrides {
		if v == nil {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return string(raw)
}

func parseSplunkO11y(t *testing.T, body string) core.EventIncomingWebhook {
	t.Helper()
	sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	events, err := SplunkObservabilityWebhook{}.ProcessEventWebook(sc, nil, "acct-1", body)
	require.NoError(t, err)
	require.Len(t, events, 1)
	return events[0]
}

func mustParseSplunkO11y(t *testing.T, body string) splunkO11yPayload {
	t.Helper()
	p, verr := parseSplunkO11yPayload(body)
	require.Nil(t, verr)
	return p
}

// The bug in #41425: a detector notification reached the Enterprise parser and
// created no event. This type parses it into one.
func TestSplunkObservabilityWebhook_DocPayloadCreatesFiringEvent(t *testing.T) {
	e := parseSplunkO11y(t, splunkO11yDocBody)

	assert.Equal(t, IntegrationSplunkObservabilityWebhook, e.EventType)
	assert.Equal(t, "BCDEFGHIJKL", e.EventId, "the incident is the occurrence: a clear closes it by this id")
	assert.Equal(t, string(event.EventStatusFiring), e.EventStatus)
	assert.Equal(t, string(event.EventPriorityHigh), e.EventPriority)
	assert.Equal(t, "Critical Alert: CPU detector (Running high)", e.EventTitle)
	assert.Contains(t, e.EventDescription, "triggered at")
	assert.Equal(t, "https://app.us1.signalfx.com/#/detector/ABCDEFGHIJK/edit?incidentId=BCDEFGHIJKL&is=anomalous", e.EventUrl)
	assert.Equal(t, time.Date(2019, 9, 24, 16, 35, 2, 0, time.UTC), e.EventCreatedAt)
	assert.True(t, e.EventEndsAt.IsZero())

	assert.Equal(t, "CPU detector", e.Investigation.RuleName)
	assert.Equal(t, "CPU detector", e.Investigation.RuleId, "aggregation_key must equal the event_rules alert")
	assert.Equal(t, event.EventStatusFiring, e.Investigation.Status)
	assert.True(t, strings.HasPrefix(e.Investigation.Fingerprint, "nbfp:"))

	assert.Equal(t, "host-1", e.EventSubjectName)
	assert.Equal(t, "host", e.EventSubjectKind)
}

// Mangglesh's sample on the issue carries timestamp as epoch milliseconds and no
// statusExtended; both forms must parse.
func TestSplunkObservabilityWebhook_IssueSamplePayload(t *testing.T) {
	body := `{
		"sf_schema": 2, "detectorId": "ABCDEFGHIJK", "detector": "CPU detector",
		"detectorUrl": "https://app.us1.signalfx.com/#/detector/ABCDEFGHIJK/incident/BCDEFGHIJKL",
		"incidentId": "BCDEFGHIJKL", "eventType": "exceedMemoryUse",
		"rule": "My detector rule", "severity": "Critical", "status": "anomalous",
		"description": "CPU utilization above 90% for 5m", "timestamp": 1792000000000,
		"inputs": {"_S1": {"key": {"host": "host-1"}, "value": 95.2}}
	}`
	e := parseSplunkO11y(t, body)
	assert.Equal(t, "BCDEFGHIJKL", e.EventId)
	assert.Equal(t, string(event.EventStatusFiring), e.EventStatus)
	assert.Equal(t, time.UnixMilli(1792000000000).UTC(), e.EventCreatedAt)
	assert.Equal(t, "CPU detector: My detector rule", e.EventTitle, "no messageTitle: detector and rule")
	assert.Equal(t, "CPU utilization above 90% for 5m", e.EventDescription)
}

func TestSplunkObservabilityWebhook_StatusMapping(t *testing.T) {
	cases := []struct {
		statusExtended string
		status         string
		want           event.EventStatus
	}{
		{"anomalous", "anomalous", event.EventStatusFiring},
		{"ok", "ok", event.EventStatusResolved},
		{"manually resolved", "ok", event.EventStatusResolved},
		{"stopped", "ok", event.EventStatusClosed},
		{"Manually Resolved", "", event.EventStatusResolved},
		// statusExtended missing: status is used.
		{"", "ok", event.EventStatusResolved},
		{"", "ANOMALOUS", event.EventStatusFiring},
	}
	for _, c := range cases {
		t.Run(c.statusExtended+"/"+c.status, func(t *testing.T) {
			overrides := map[string]any{"statusExtended": nil, "status": nil}
			if c.statusExtended != "" {
				overrides["statusExtended"] = c.statusExtended
			}
			if c.status != "" {
				overrides["status"] = c.status
			}
			e := parseSplunkO11y(t, splunkO11yBody(t, overrides))
			assert.Equal(t, string(c.want), e.EventStatus)
			assert.Equal(t, c.want, e.Investigation.Status)
			assert.Equal(t, "BCDEFGHIJKL", e.EventId, "trigger and clear share the incident id")
			if c.want != event.EventStatusFiring {
				assert.Equal(t, time.Date(2019, 9, 24, 16, 35, 2, 0, time.UTC), e.EventEndsAt, "a clear ends at its timestamp")
				assert.True(t, e.EventCreatedAt.IsZero())
			}
		})
	}
}

func TestSplunkObservabilityWebhook_ValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{"not json", "detector fired", []string{"payload"}},
		{"empty", "", []string{"payload"}},
		{"broken json", `{"detectorId": `, []string{"payload"}},
		{"missing detectorId", splunkO11yBody(t, map[string]any{"detectorId": nil}), []string{"detectorId"}},
		{"missing incidentId", splunkO11yBody(t, map[string]any{"incidentId": ""}), []string{"incidentId"}},
		{"unknown status", splunkO11yBody(t, map[string]any{"statusExtended": "flapping"}), []string{"status"}},
		{"missing status", splunkO11yBody(t, map[string]any{"statusExtended": nil, "status": nil}), []string{"status"}},
		// The Splunk Enterprise saved-search body is not a detector notification.
		{"enterprise body", `{"sid": "scheduler__admin__1", "search_name": "Checkout errors", "result": {"host": "web-1"}}`,
			[]string{"detectorId", "incidentId", "status"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := SplunkObservabilityWebhook{}.ValidateWebhookPayload(c.body)
			require.Error(t, err)
			verr, ok := err.(*core.WebhookValidationError)
			require.True(t, ok, "a *WebhookValidationError, so the handler returns its reasons with a 400")
			var got []string
			for _, item := range verr.Items {
				assert.Equal(t, -1, item.Index)
				assert.NotEmpty(t, item.Reason)
				got = append(got, item.Field)
			}
			assert.Equal(t, c.fields, got)

			// The async parser fails the same way, so a replayed delivery cannot slip past.
			sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
			_, perr := SplunkObservabilityWebhook{}.ProcessEventWebook(sc, nil, "acct-1", c.body)
			require.Error(t, perr)
		})
	}
	require.NoError(t, SplunkObservabilityWebhook{}.ValidateWebhookPayload(splunkO11yDocBody))
}

func TestSplunkObservabilityWebhook_SeverityMapping(t *testing.T) {
	cases := map[string]event.EventPriority{
		"Critical": event.EventPriorityHigh,
		"Major":    event.EventPriorityHigh,
		"Minor":    event.EventPriorityMedium,
		"Warning":  event.EventPriorityMedium,
		"Info":     event.EventPriorityInfo,
		"":         event.EventPriorityLow,
		"other":    event.EventPriorityLow,
	}
	for severity, want := range cases {
		assert.Equal(t, want, mapSplunkO11ySeverity(severity), severity)
	}
}

func TestSplunkObservabilityWebhook_TimestampForms(t *testing.T) {
	want := time.Date(2019, 9, 24, 16, 35, 2, 0, time.UTC)
	assert.Equal(t, want, splunkO11yTime(json.RawMessage(`"2019-09-24T16:35:02Z"`)))
	assert.Equal(t, want.Add(123*time.Millisecond), splunkO11yTime(json.RawMessage(`"2019-09-24T16:35:02.123Z"`)))
	assert.Equal(t, want, splunkO11yTime(json.RawMessage(`1569342902000`)), "epoch ms")
	assert.Equal(t, want, splunkO11yTime(json.RawMessage(`"1569342902000"`)), "epoch ms as a string")
	assert.Equal(t, want, splunkO11yTime(json.RawMessage(`1569342902`)), "epoch seconds")
	assert.True(t, splunkO11yTime(nil).IsZero())
	assert.True(t, splunkO11yTime(json.RawMessage(`"yesterday"`)).IsZero())
	assert.True(t, splunkO11yTime(json.RawMessage(`null`)).IsZero())
}

func TestSplunkObservabilityWebhook_LabelsAndSubject(t *testing.T) {
	body := splunkO11yBody(t, map[string]any{
		"inputs": map[string]any{
			"_S1": map[string]any{"key": map[string]any{"host.name": "db-7", "region": "us-east-1", "rule": "from-dimension"}},
			"_S2": map[string]any{"key": map[string]any{"region": "ignored-duplicate", "shard": 3}},
		},
	})
	e := parseSplunkO11y(t, body)
	labels := e.Investigation.Labels
	assert.Equal(t, "CPU detector", labels["detector"])
	assert.Equal(t, "ABCDEFGHIJK", labels["detector_id"])
	assert.Equal(t, "Running high", labels["rule"], "a fixed label wins over a dimension of the same name")
	assert.Equal(t, "BCDEFGHIJKL", labels["incident_id"])
	assert.Equal(t, "Critical", labels["splunk_severity"])
	assert.Equal(t, "anomalous", labels["status_extended"])
	assert.Equal(t, "db-7", labels["host.name"])
	assert.Equal(t, "us-east-1", labels["region"], "the first input (by name) wins")
	assert.Equal(t, "3", labels["shard"])

	assert.Equal(t, "db-7", e.EventSubjectName, "host.name names the host when host is absent")
	assert.Equal(t, "host", e.EventSubjectKind)

	noHost := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"inputs": nil}))
	assert.Empty(t, noHost.EventSubjectName)
}

func TestSplunkObservabilityWebhook_FingerprintFollowsSeriesNotIncident(t *testing.T) {
	first := parseSplunkO11y(t, splunkO11yDocBody)
	second := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "ZZZZZZZZZZZ"}))
	assert.NotEqual(t, first.EventId, second.EventId, "a new incident is a new event")
	assert.Equal(t, first.Investigation.Fingerprint, second.Investigation.Fingerprint, "same detector, rule and dimensions")

	otherHost := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{
		"inputs": map[string]any{"_S2": map[string]any{"key": map[string]any{"host": "host-2", "sf_metric": "cpu.utilization"}}},
	}))
	assert.NotEqual(t, first.Investigation.Fingerprint, otherHost.Investigation.Fingerprint, "another series of the detector")

	otherRule := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"rule": "Running very high"}))
	assert.NotEqual(t, first.Investigation.Fingerprint, otherRule.Investigation.Fingerprint)

	clear := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"statusExtended": "ok", "status": "ok"}))
	assert.Equal(t, first.Investigation.Fingerprint, clear.Investigation.Fingerprint)
}

// The event_rules row is one per detector, keyed on its name (the value the
// event's aggregation_key carries, so FindEventRuleID finds it), and never on the
// incident: #42293 is that mistake in the Enterprise parser.
func TestSplunkObservabilityWebhook_EventRule(t *testing.T) {
	p := mustParseSplunkO11y(t, splunkO11yDocBody)
	rule := splunkO11yEventRule("acct-1", p, mapSplunkO11ySeverity(p.Severity))
	assert.Equal(t, IntegrationSplunkObservabilityWebhook, rule.Source)
	assert.Equal(t, "CPU detector", rule.Alert)
	assert.Equal(t, "ABCDEFGHIJK", rule.ExternalRuleID)
	assert.Equal(t, "metric", rule.AlertType)
	assert.Equal(t, "critical", rule.Severity)
	assert.Equal(t, "acct-1", rule.AccountID)
	assert.Empty(t, rule.Expr)
	assert.True(t, rule.Enabled)

	e := mapSplunkO11yToEvent("acct-1", p)
	assert.Equal(t, rule.Alert, e.Investigation.RuleId, "aggregation_key and event_rules.alert must agree")

	other := mustParseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "ZZZZZZZZZZZ"}))
	assert.Equal(t, rule, splunkO11yEventRule("acct-1", other, mapSplunkO11ySeverity(other.Severity)),
		"another incident of the detector writes the same row")

	minor := mustParseSplunkO11y(t, splunkO11yBody(t, map[string]any{"severity": "Minor"}))
	assert.Equal(t, "warning", splunkO11yEventRule("acct-1", minor, mapSplunkO11ySeverity(minor.Severity)).Severity)
}

// A body without a detector name still makes an event, named by the detector id,
// but no rule row: the row would be named by an opaque id.
func TestSplunkObservabilityWebhook_NoDetectorName(t *testing.T) {
	e := parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"detector": nil, "messageTitle": nil}))
	assert.Equal(t, "ABCDEFGHIJK", e.Investigation.RuleId)
	assert.Equal(t, "ABCDEFGHIJK: Running high", e.EventTitle)
}

func TestSplunkObservabilityWebhook_Registration(t *testing.T) {
	integration, ok := core.GetIntegration(IntegrationSplunkObservabilityWebhook)
	require.True(t, ok)
	assert.Equal(t, core.IntegrationCategoryIncidentWebhook, integration.Category())
	_, isValidator := integration.(core.WebhookPayloadValidator)
	assert.True(t, isValidator, "an unparseable delivery must get a 400, not a 200 that fails later")
	skipper, isSkipper := integration.(core.ResolvedReplaySkipper)
	require.True(t, isSkipper)
	assert.True(t, skipper.SkipResolvedReplay())

	// The Enterprise type keeps its 200-then-parse behaviour: a validator there
	// would turn an unlinked account into a 400 for existing integrations.
	enterprise, ok := core.GetIntegration(IntegrationSplunkWebhook)
	require.True(t, ok)
	_, enterpriseValidates := enterprise.(core.WebhookPayloadValidator)
	assert.False(t, enterpriseValidates)
}
