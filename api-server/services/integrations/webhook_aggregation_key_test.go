package integrations

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An event's aggregation_key is its Investigation.RuleId (core.convertWebhookEventToEvent
// copies it), and event.registerNativeEventTypeRule registers every aggregation_key it
// has not seen as an Event Type in event_rules. A parser whose RuleId comes from a
// per-delivery or per-incident id therefore adds one dead event_rules row per firing,
// unless it marks the event with event.LabelUnstableAggregationKey. Zenduty, Datadog,
// SolarWinds and Splunk each shipped that bug in turn; this file makes every parser
// answer the question before it ships.

type aggregationKeyWant string

const (
	// Two deliveries of the same alert share the RuleId, and it is not flagged: it is
	// a real event type and must stay registrable.
	aggregationKeyStable aggregationKeyWant = "stable"
	// The RuleId cannot be trusted as an event type; both deliveries carry the flag.
	aggregationKeyFlagged aggregationKeyWant = "flagged"
)

type aggregationKeyCase struct {
	name string
	want aggregationKeyWant
	// deliveries parses two deliveries of one alert that differ only in the ids
	// the provider mints per firing (search job, problem, incident, ...).
	deliveries func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook)
}

// parseOne runs a parser's ProcessEventWebook without a database: the provider API
// lookups and the background event-rule writes the parsers start only log without one.
func parseOne(t *testing.T, webhook core.EventIncomingTroubleshootWebhookIntegration, settings []core.IntegrationConfigValue, payload string) core.EventIncomingWebhook {
	t.Helper()
	sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	got, err := singleEvent(webhook.ProcessEventWebook(sc, settings, "acct-1", payload))
	require.NoError(t, err)
	return got
}

func parsePair(webhook core.EventIncomingTroubleshootWebhookIntegration, settings []core.IntegrationConfigValue, first, second string) func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
	return func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
		return parseOne(t, webhook, settings, first), parseOne(t, webhook, settings, second)
	}
}

func splunkSavedSearchBody(sid, searchName string) string {
	body := map[string]any{
		"sid": sid, "app": "search", "owner": "admin", "trigger_time": 1792000000,
		"result": map[string]any{"host": "demo-host-1", "source": "/var/log/demo.log", "sourcetype": "demo:log", "index": "main", "severity": "critical"},
	}
	if searchName != "" {
		body["search_name"] = searchName
	}
	b, _ := json.Marshal(body)
	return string(b)
}

func dynatraceClassicBody(problemID string) string {
	return `{"State":"OPEN","ProblemID":"` + problemID + `","ProblemTitle":"CPU saturation","ProblemSeverity":"RESOURCE_CONTENTION",
		"ProblemImpact":"INFRASTRUCTURE","ProblemURL":"https://dt.example.com/#problems/problemdetails;pid=` + problemID + `",
		"ImpactedEntities":[{"entityId":{"id":"HOST-1","type":"HOST"},"name":"db01","entityType":"HOST"}]}`
}

func dynatraceDavisProblemBody(displayID string) string {
	return `{"event.kind":"DAVIS_PROBLEM","event.status":"ACTIVE","event.name":"CPU saturation","event.category":"RESOURCE_CONTENTION",
		"event.id":"-1-` + displayID + `","display_id":"` + displayID + `"}`
}

func serviceNowEmEventBody(messageKey, sysID string) string {
	return `{"source":"SCOM","event_class":"disk","message_key":"` + messageKey + `","sys_id":"` + sysID + `","node":"db01",
		"description":"Disk full on db01","severity":"2","state":"Ready"}`
}

func serviceNowIncidentBody(number, sysID string) string {
	return `{"number":"` + number + `","sys_id":"` + sysID + `","short_description":"Disk full on db01",
		"incident_state":"1","priority":"2","opened_at":"2026-09-29 10:00:00"}`
}

func solarWindsEntityBody(triggerID string) string {
	return `{"type":"entity-metric-raw","name":"High CPU","severity":"CRITICAL","priority":"HIGH","condition":"cpu > 90",
		"alertDefinitionId":"def-1","triggerId":"` + triggerID + `",
		"entities":[{"type":"KubernetesPod","entityId":"e-1","displayName":"api-0"}]}`
}

// webhookAggregationKeyCases runs each parser's real code on two deliveries of one
// alert. Only parsers that run without a database or the provider's API are here.
var webhookAggregationKeyCases = map[string][]aggregationKeyCase{
	IntegrationSplunkWebhook: {
		{
			// sid is the search-job id, new on every scheduled run; the saved-search
			// name is the alert. Keying on the sid minted one Event Type per run (#42293).
			name: "saved search keyed on search_name, not the per-run sid",
			want: aggregationKeyStable,
			deliveries: parsePair(SplunkWebhook{}, nil,
				splunkSavedSearchBody("scheduler__admin__search__RMD5demo_at_1792000000_1", "nb demo saved search"),
				splunkSavedSearchBody("scheduler__admin__search__RMD5demo_at_1792000060_2", "nb demo saved search")),
		},
		{
			name: "no search_name: the sid is all there is",
			want: aggregationKeyFlagged,
			deliveries: parsePair(SplunkWebhook{}, nil,
				splunkSavedSearchBody("scheduler__admin__search__RMD5demo_at_1792000000_1", ""),
				splunkSavedSearchBody("scheduler__admin__search__RMD5demo_at_1792000060_2", "")),
		},
	},
	IntegrationSplunkObservabilityWebhook: {
		{
			// incidentId is new per incident; the detector name is the alert.
			name: "detector keyed on its name, not the per-incident id",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				return parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "INC0000001"})),
					parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "INC0000002"}))
			},
		},
		{
			// With no name the detector id stands in, flagged so no rule row is registered.
			name: "no detector name: keyed on detectorId, flagged",
			want: aggregationKeyFlagged,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				return parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "INC0000001", "detector": nil, "messageTitle": nil})),
					parseSplunkO11y(t, splunkO11yBody(t, map[string]any{"incidentId": "INC0000002", "detector": nil, "messageTitle": nil}))
			},
		},
	},
	IntegrationDynatraceWebhook: {
		{
			// A recurrence of the same problem is a new problem with a new P- id; the
			// parser's own event rule is keyed on the title.
			name:       "classic problem keyed on ProblemID",
			want:       aggregationKeyFlagged,
			deliveries: parsePair(DynatraceWebhook{}, nil, dynatraceClassicBody("P-2611001"), dynatraceClassicBody("P-2611002")),
		},
		{
			name:       "OpenPipeline problem keyed on display_id",
			want:       aggregationKeyFlagged,
			deliveries: parsePair(DynatraceWebhook{}, nil, dynatraceDavisProblemBody("P-2611001"), dynatraceDavisProblemBody("P-2611002")),
		},
		{
			name: "Davis event keyed on event.id",
			want: aggregationKeyFlagged,
			deliveries: parsePair(DynatraceWebhook{}, nil,
				strings.Replace(sampleDavisEventPayload, "-8050061476469882796_1776146040754", "-8050061476469882796_1776146040001", 1),
				strings.Replace(sampleDavisEventPayload, "-8050061476469882796_1776146040754", "-8050061476469882796_1776146040002", 1)),
		},
	},
	IntegrationServicenowWebhook: {
		{
			// Every incident gets its own INC number.
			name: "incident keyed on its number",
			want: aggregationKeyFlagged,
			deliveries: parsePair(ServiceNowWebhook{}, nil,
				serviceNowIncidentBody("INC0010001", "46d44a5dc0a8010e0034d3fd6b2e1a01"),
				serviceNowIncidentBody("INC0010002", "46d44a5dc0a8010e0034d3fd6b2e1a02")),
		},
		{
			name: "em_event keyed on its message_key",
			want: aggregationKeyStable,
			deliveries: parsePair(ServiceNowWebhook{}, nil,
				serviceNowEmEventBody("SCOM_db01_disk", "a1"), serviceNowEmEventBody("SCOM_db01_disk", "a2")),
		},
		{
			name: "em_event without message_key falls back to its record sys_id",
			want: aggregationKeyFlagged,
			deliveries: parsePair(ServiceNowWebhook{}, nil,
				serviceNowEmEventBody("", "a1"), serviceNowEmEventBody("", "a2")),
		},
	},
	IntegrationSolarWindsWebhook: {
		{
			// The key is a hash, stable per alert and entity, but the parser's own
			// rule is keyed on the title: registering the hash would add a second row.
			name:       "entity alert keyed on a derived fingerprint",
			want:       aggregationKeyFlagged,
			deliveries: parsePair(SolarWindsWebhook{}, nil, solarWindsEntityBody("t-1"), solarWindsEntityBody("t-2")),
		},
	},
	IntegrationPrometheusAlertManagerWebhook: {
		{
			name: "alertname",
			want: aggregationKeyStable,
			deliveries: parsePair(PrometheusAlertManagerWebhook{}, nil,
				alertmanagerStyleBody("firing", "2026-06-01T10:00:00Z", "fp-1"),
				alertmanagerStyleBody("firing", "2026-06-01T11:00:00Z", "fp-1")),
		},
	},
	IntegrationCubeAPMWebhook: {
		{
			name: "alertname",
			want: aggregationKeyStable,
			deliveries: parsePair(CubeAPMWebhook{}, nil,
				alertmanagerStyleBody("firing", "2026-06-01T10:00:00Z", "fp-1"),
				alertmanagerStyleBody("firing", "2026-06-01T11:00:00Z", "fp-1")),
		},
	},
	IntegrationSigNozWebhook: {
		{
			name: "alertname",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				stubSigNozRuleRegistration(t)
				return parsePair(SigNozWebhook{}, nil,
					alertmanagerStyleBody("firing", "2026-06-01T10:00:00Z", "fp-1"),
					alertmanagerStyleBody("firing", "2026-06-01T11:00:00Z", "fp-1"))(t)
			},
		},
	},
	IntegrationGrafanaWebhook: {
		{
			name: "alertname",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				parse := func(startsAt string) core.EventIncomingWebhook {
					e, err := mapGrafanaAlertToEvent("acct-1", map[string]any{
						"status": "firing", "fingerprint": "abc123", "startsAt": startsAt,
						"labels": map[string]any{"alertname": "HighCPU", "pod": "api-0"},
					})
					require.NoError(t, err)
					return *e
				}
				return parse("2026-06-01T10:00:00Z"), parse("2026-06-01T11:00:00Z")
			},
		},
	},
	IntegrationElasticsearchWebhook: {
		{
			name: "Kibana rule id",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				parse := func(uuid string) core.EventIncomingWebhook {
					payload := canonicalKibanaPayload()
					payload["alert"] = map[string]any{"id": "kubewatch", "uuid": uuid, "action_group": "query matched"}
					e, err := mapElasticsearchAlertToEvent("acct-1", payload)
					require.NoError(t, err)
					return *e
				}
				return parse("6f1c2a9e-0b7d-4c1a-9e55-3d2b8f4a7c10"), parse("6f1c2a9e-0b7d-4c1a-9e55-3d2b8f4a7c11")
			},
		},
	},
	IntegrationScienceLogicWebhook: {
		{
			name: "event policy name",
			want: aggregationKeyStable,
			deliveries: parsePair(ScienceLogicWebhook{}, sl1Settings(),
				sl1Body(map[string]string{"event_id": "941756"}), sl1Body(map[string]string{"event_id": "941799"})),
		},
	},
	IntegrationSite24x7Webhook: {
		{
			name: "monitor type and alert class",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				// A DOWN post also resolves the threshold alert; the firing is item 0.
				parse := func(outage string) core.EventIncomingWebhook {
					return mustProcessS247(t, `{"STATUS":"DOWN","MONITOR_ID_IN_TEXT":"91234000000007007","MONITORNAME":"web-portal-01","MONITORTYPE":"SERVER","OUTAGE_TIME_UNIX_FORMAT":"`+outage+`","ATTRIBUTE_NAMES":"AVAILABILITY"}`)[0]
				}
				return parse("1795349932036"), parse("1795359932036")
			},
		},
	},
	IntegrationOrionWebhook: {
		{
			name: "alert name",
			want: aggregationKeyStable,
			deliveries: parsePair(OrionWebhook{}, orionSettings(),
				orionBody(map[string]string{"alert_active_id": "18"}), orionBody(map[string]string{"alert_active_id": "19"})),
		},
	},
	IntegrationEventWebhook: {
		{
			name: "sender's rule_name",
			want: aggregationKeyStable,
			deliveries: func(t *testing.T) (core.EventIncomingWebhook, core.EventIncomingWebhook) {
				parse := func(id string) core.EventIncomingWebhook {
					items, verr := parseEventWebhookPayload(`{"id": "` + id + `", "fingerprint": "fp-1", "status": "firing",
						"title": "Checkout errors", "rule_name": "checkout-errors", "source_tool": "uptime-kuma"}`)
					require.Nil(t, verr)
					require.Len(t, items, 1)
					return buildEventWebhookEvent("integration-1", "acct-1", items[0])
				}
				return parse("alert-1"), parse("alert-2")
			},
		},
	},
}

// webhookAggregationKeyUnchecked names the parsers whose RuleId is NOT exercised
// above, with where it comes from and why it is not run here.
var webhookAggregationKeyUnchecked = map[string]string{
	IntegrationDatadogWebhook:       "monitor name, flagged when only the monitor id is left (datadogRuleID); needs the Datadog API",
	IntegrationZendutyWebhook:       "alertname/rulename, flagged when only the incident unique_id is left; needs the Zenduty API",
	IntegrationPagerdutyWebhook:     "alertname, Last9 rule_id, Chronosphere monitor, or the PagerDuty service name; needs the PagerDuty API",
	IntegrationNewRelicWebhook:      "condition family id or condition name; needs the New Relic API",
	IntegrationAzureMonitorWebhook:  "essentials.alertRule (the rule name); resolves the account from the database",
	IntegrationGCPMonitoringWebhook: "alerting policy name; normalized by cloud-collector, which ProcessEventWebook calls",
	IntegrationOpenObserveWebhook:   "alert name, the same name its own event rule is written under",
	IntegrationGenericWebhook:       "never sets a RuleId, so no event is created and nothing is registered",
}

func TestEveryWebhookParserDeclaresItsAggregationKey(t *testing.T) {
	registered := map[string]bool{}
	for _, integration := range core.RegisteredIntegrations() {
		if _, ok := integration.(core.EventIncomingTroubleshootWebhookIntegration); ok {
			registered[integration.Name()] = true
		}
	}
	require.NotEmpty(t, registered, "no webhook parsers registered — is the package init running?")

	var undeclared []string
	for name := range registered {
		_, checked := webhookAggregationKeyCases[name]
		_, unchecked := webhookAggregationKeyUnchecked[name]
		if checked == unchecked {
			undeclared = append(undeclared, name)
		}
	}
	sort.Strings(undeclared)
	assert.Empty(t, undeclared, "each webhook parser must be in exactly one of webhookAggregationKeyCases or webhookAggregationKeyUnchecked")

	for name := range webhookAggregationKeyCases {
		assert.True(t, registered[name], "%s has aggregation-key cases but is no longer registered", name)
	}
	for name, why := range webhookAggregationKeyUnchecked {
		assert.True(t, registered[name], "%s is listed as unchecked but is no longer registered", name)
		assert.NotEmpty(t, why, "%s: say where its RuleId comes from", name)
	}
}

func TestWebhookAggregationKeyIsStableOrFlagged(t *testing.T) {
	flagged := func(e core.EventIncomingWebhook) bool {
		return e.Investigation.Labels[event.LabelUnstableAggregationKey] == "true"
	}
	for name, cases := range webhookAggregationKeyCases {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				first, second := tc.deliveries(t)
				require.NotEmpty(t, first.Investigation.RuleId, "an event without a RuleId is never created")
				switch tc.want {
				case aggregationKeyStable:
					assert.Equal(t, first.Investigation.RuleId, second.Investigation.RuleId,
						"two deliveries of one alert must share the aggregation_key")
					assert.False(t, flagged(first) || flagged(second),
						"a stable aggregation_key is a real event type; flagging it hides it from the Event Type picker")
				case aggregationKeyFlagged:
					assert.True(t, flagged(first) && flagged(second),
						"aggregation_key %q is not a stable alert identity, so it must carry %s or it becomes an event_rules row per firing",
						first.Investigation.RuleId, event.LabelUnstableAggregationKey)
				default:
					t.Fatalf("unknown expectation %q", tc.want)
				}
			})
		}
	}
}
