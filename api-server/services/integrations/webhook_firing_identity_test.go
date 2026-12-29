package integrations

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"sort"
	"strconv"
	"testing"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type firingIdentityMode string

const (
	// The parser sets core.EventIncomingWebhook.FiringKey; the framework gives each
	// firing its own events row. Needs a fire→resolve→fire test below.
	firingKeyMode firingIdentityMode = "firing_key"
	// The parser's EventId already changes from one firing to the next.
	perFiringEventId firingIdentityMode = "per_firing_event_id"
	// EventId is stable across firings and the payload offers no per-firing key, so
	// a firing after the alert's row closed is folded into that closed row.
	noFiringIdentity firingIdentityMode = "none"
)

type firingIdentity struct {
	mode firingIdentityMode
	// For per_firing_event_id: the payload field that changes per firing.
	// For none: why there is no key, and what would supply one.
	detail string
}

// webhookFiringIdentity records how every webhook parser tells one firing of an
// alert from the next. It exists because a parser whose EventId is stable per
// alert silently swallows every firing after the first close: GCP monitoring did,
// then Alertmanager, Grafana and CubeAPM did. A declaration cannot prove a claim,
// but it makes each parser's answer visible in one place, and a new parser cannot
// ship without one (TestEveryWebhookParserDeclaresFiringIdentity).
var webhookFiringIdentity = map[string]firingIdentity{
	IntegrationPrometheusAlertManagerWebhook: {firingKeyMode, "startsAt"},
	IntegrationGrafanaWebhook:                {firingKeyMode, "startsAt"},
	IntegrationCubeAPMWebhook:                {firingKeyMode, "startsAt"},
	IntegrationElasticsearchWebhook:          {firingKeyMode, "alert.uuid ({{alert.uuid}}, Kibana 8.8+); a body without it has no per-firing key"},
	IntegrationSigNozWebhook:                 {firingKeyMode, "startsAt"},
	IntegrationOrionWebhook:                  {firingKeyMode, "alert_active_id (${N=Alerting;M=AlertActiveID}), the same on a trigger and its reset (verified on Orion 2026.4.0); empty under Orion's Test"},
	IntegrationScienceLogicWebhook:           {firingKeyMode, "event_id (%e): the same on every repeat and on its clear; a firing after a clear gets a new id (verified through the SL1 12.3.14 REST API)"},
	IntegrationSite24x7Webhook:               {firingKeyMode, "OUTAGE_TIME_UNIX_FORMAT: the same on a firing and its UP, for TROUBLE→UP and DOWN→UP (verified on a live Site24x7 account); a resolve of the other class implied by a firing post carries none"},

	IntegrationZendutyWebhook:       {perFiringEventId, "incident unique_id"},
	IntegrationPagerdutyWebhook:     {perFiringEventId, "incident id"},
	IntegrationGCPMonitoringWebhook: {perFiringEventId, "incident.incident_id"},
	IntegrationDatadogWebhook:       {perFiringEventId, "event id ($ID) per notification, with a FiringKey so a re-notification updates its group's open event; incident_uuid for incidents"},
	IntegrationDynatraceWebhook:     {perFiringEventId, "problem id / davis event id"},
	IntegrationAzureMonitorWebhook:  {perFiringEventId, "essentials.alertId (one per fired alert instance)"},
	IntegrationNewRelicWebhook:      {perFiringEventId, "issue id / incident id"},
	IntegrationSplunkWebhook:        {perFiringEventId, "sid (search job id); falls back to search_name, which is per alert"},
	IntegrationGenericWebhook:       {perFiringEventId, "random id per delivery"},
	IntegrationEventWebhook:         {perFiringEventId, "sender's id, required to name one firing (contract)"},

	IntegrationSplunkObservabilityWebhook: {perFiringEventId, "incidentId: one per incident, the same on its trigger and its clear (Splunk docs; unverified against a live detector)"},

	IntegrationOpenObserveWebhook: {noFiringIdentity, "fingerprint is derived from alert identity and OpenObserve sends no resolve"},
	IntegrationServicenowWebhook:  {noFiringIdentity, "message key / fingerprint are per alert and the start is the delivery time"},
	IntegrationSolarWindsWebhook:  {noFiringIdentity, "triggerId is documented as per alert instance, unverified: no payload fixtures"},
}

func TestEveryWebhookParserDeclaresFiringIdentity(t *testing.T) {
	registered := map[string]bool{}
	for _, integration := range core.RegisteredIntegrations() {
		if _, ok := integration.(core.EventIncomingTroubleshootWebhookIntegration); !ok {
			continue
		}
		registered[integration.Name()] = true
	}
	require.NotEmpty(t, registered, "no webhook parsers registered — is the package init running?")

	var undeclared []string
	for name := range registered {
		declared, ok := webhookFiringIdentity[name]
		if !ok {
			undeclared = append(undeclared, name)
			continue
		}
		assert.NotEmpty(t, declared.detail, "%s: say which field identifies a firing, or why none does", name)
	}
	sort.Strings(undeclared)
	assert.Empty(t, undeclared, "declare how these webhook parsers identify a firing in webhookFiringIdentity")

	for name := range webhookFiringIdentity {
		assert.True(t, registered[name], "%s is declared but no longer registered as a webhook parser", name)
	}
}

// firingKeySequence parses one delivery of a single alert for one parser.
type firingKeySequence func(status, startsAt, fingerprint string) (core.EventIncomingWebhook, error)

func alertmanagerStyleBody(status, startsAt, fingerprint string) string {
	return fmt.Sprintf(`{"status": %[1]q, "alerts": [{
		"status": %[1]q,
		"labels": {"alertname": "HighErrorRate", "severity": "critical", "namespace": "payments", "deployment": "checkout-api"},
		"annotations": {"summary": "Checkout error rate above 5%%"},
		"startsAt": %[2]q,
		"endsAt": "0001-01-01T00:00:00Z",
		"generatorURL": "https://alerts.example.com/graph",
		"fingerprint": %[3]q
	}]}`, status, startsAt, fingerprint)
}

func singleEvent(events []core.EventIncomingWebhook, err error) (core.EventIncomingWebhook, error) {
	if err != nil {
		return core.EventIncomingWebhook{}, err
	}
	if len(events) != 1 {
		return core.EventIncomingWebhook{}, fmt.Errorf("expected 1 event, got %d", len(events))
	}
	return events[0], nil
}

var firingKeyParsers = map[string]firingKeySequence{
	IntegrationPrometheusAlertManagerWebhook: func(status, startsAt, fingerprint string) (core.EventIncomingWebhook, error) {
		sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
		return singleEvent(PrometheusAlertManagerWebhook{}.ProcessEventWebook(sc, nil, "acct-1", alertmanagerStyleBody(status, startsAt, fingerprint)))
	},
	IntegrationCubeAPMWebhook: func(status, startsAt, fingerprint string) (core.EventIncomingWebhook, error) {
		sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
		return singleEvent(CubeAPMWebhook{}.ProcessEventWebook(sc, nil, "acct-1", alertmanagerStyleBody(status, startsAt, fingerprint)))
	},
	IntegrationSigNozWebhook: func(status, startsAt, fingerprint string) (core.EventIncomingWebhook, error) {
		sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
		return singleEvent(SigNozWebhook{}.ProcessEventWebook(sc, nil, "acct-1", alertmanagerStyleBody(status, startsAt, fingerprint)))
	},
	IntegrationGrafanaWebhook: func(status, startsAt, fingerprint string) (core.EventIncomingWebhook, error) {
		event, err := mapGrafanaAlertToEvent("acct-1", map[string]any{
			"status":      status,
			"fingerprint": fingerprint,
			"startsAt":    startsAt,
			"endsAt":      "0001-01-01T00:00:00Z",
			"labels":      map[string]any{"alertname": "HighErrorRate", "severity": "critical"},
			"annotations": map[string]any{"summary": "Checkout error rate above 5%"},
		})
		if err != nil {
			return core.EventIncomingWebhook{}, err
		}
		return *event, nil
	},
}

// firingIdSequence parses one delivery of a single alert for a parser whose firing
// key is an id the payload carries, not the time the firing began.
type firingIdSequence func(status, firingId string) (core.EventIncomingWebhook, error)

var firingIdParsers = map[string]firingIdSequence{
	IntegrationSite24x7Webhook: func(status, firingId string) (core.EventIncomingWebhook, error) {
		// A TROUBLE post fires the threshold alert (and resolves down); UP resolves both.
		s247Status := map[string]string{"firing": "TROUBLE", "resolved": "UP"}[status]
		body := map[string]any{"STATUS": s247Status, "MONITOR_ID_IN_TEXT": "91234000000007007", "MONITORNAME": "web-portal-01",
			"MONITORTYPE": "SERVER", "ALERT_TIME": "1795349470075"}
		if firingId != "" {
			// The firing key is the outage start in epoch ms; derive a distinct one per id.
			body["OUTAGE_TIME_UNIX_FORMAT"] = strconv.FormatInt(1795349470075+int64(crc32.ChecksumIEEE([]byte(firingId))%1000000), 10)
		}
		b, _ := json.Marshal(body)
		events, err := Site24x7Webhook{}.ProcessEventWebook(security.NewRequestContextForSuperAdmin(nil, nil, nil),
			[]core.IntegrationConfigValue{{Name: core.SyntheticIntegrationIdKey, Value: "integration-1"}}, "acct-1", string(b))
		if err != nil {
			return core.EventIncomingWebhook{}, err
		}
		for _, e := range events {
			if e.Investigation.Labels["s247_class"] == site24x7ClassThreshold {
				return e, nil
			}
		}
		return core.EventIncomingWebhook{}, fmt.Errorf("no threshold delivery")
	},
	IntegrationScienceLogicWebhook: func(status, firingId string) (core.EventIncomingWebhook, error) {
		return singleEvent(processSL1(sl1Settings(), sl1Body(map[string]string{"status": status, "event_id": firingId})))
	},
	IntegrationOrionWebhook: func(status, firingId string) (core.EventIncomingWebhook, error) {
		sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
		return singleEvent(OrionWebhook{}.ProcessEventWebook(sc, orionSettings(), "acct-1",
			orionBody(map[string]string{"status": status, "alert_active_id": firingId})))
	},
	IntegrationElasticsearchWebhook: func(status, firingId string) (core.EventIncomingWebhook, error) {
		payload := canonicalKibanaPayload()
		payload["status"] = status
		payload["alert"] = map[string]any{"id": "kubewatch", "uuid": firingId, "action_group": "query matched"}
		event, err := mapElasticsearchAlertToEvent("acct-1", payload)
		if err != nil {
			return core.EventIncomingWebhook{}, err
		}
		return *event, nil
	},
}

// assertFiringsSeparated holds for every firing-key parser, whatever its key is
// made of: first and repeat are two notifications of one firing, resolved ends
// it, and second is the same alert firing again.
func assertFiringsSeparated(t *testing.T, first, repeat, resolved, second core.EventIncomingWebhook) {
	t.Helper()
	require.NotEmpty(t, first.FiringKey)
	assert.Equal(t, first.FiringKey, repeat.FiringKey, "a repeat notification is the same firing")
	assert.Equal(t, first.FiringKey, resolved.FiringKey, "the resolve belongs to the firing it ends")
	assert.NotEqual(t, first.FiringKey, second.FiringKey, "firing again after a resolve is a new firing")

	// The alert's identity does not change between firings: resolve, replay
	// and the stored delivery log all key on it.
	for _, e := range []core.EventIncomingWebhook{repeat, resolved, second} {
		assert.Equal(t, first.EventId, e.EventId)
		assert.Equal(t, first.Investigation.Fingerprint, e.Investigation.Fingerprint)
	}
}

func TestFiringKeyParsersSeparateFirings(t *testing.T) {
	for name, declared := range webhookFiringIdentity {
		if declared.mode == firingKeyMode {
			_, byStart := firingKeyParsers[name]
			_, byId := firingIdParsers[name]
			assert.True(t, byStart || byId, "%s declares a firing key but has no fire→resolve→fire test", name)
		}
	}

	for name, parse := range firingKeyParsers {
		t.Run(name, func(t *testing.T) {
			mustParse := func(status, startsAt, fingerprint string) core.EventIncomingWebhook {
				e, err := parse(status, startsAt, fingerprint)
				require.NoError(t, err)
				return e
			}
			first := mustParse("firing", "2026-06-01T10:00:00.250Z", "3f2c9a1b7d4e6a80")
			repeat := mustParse("firing", "2026-06-01T10:00:00.250Z", "3f2c9a1b7d4e6a80")
			resolved := mustParse("resolved", "2026-06-01T10:00:00.250Z", "3f2c9a1b7d4e6a80")
			second := mustParse("firing", "2026-06-01T10:23:30.250Z", "3f2c9a1b7d4e6a80")

			assertFiringsSeparated(t, first, repeat, resolved, second)

			shifted := mustParse("firing", "2026-06-01T15:30:00.250+05:30", "3f2c9a1b7d4e6a80")
			assert.Equal(t, first.FiringKey, shifted.FiringKey, "the key is the instant, whatever offset the payload uses")

			// Rejecting the delivery (Grafana does) is as good as leaving the key empty.
			if noFingerprint, err := parse("firing", "2026-06-01T10:00:00.250Z", ""); err == nil {
				assert.Empty(t, noFingerprint.FiringKey, "without a fingerprint there is no alert to key a firing of")
			}
		})
	}
}

func TestFiringIdParsersSeparateFirings(t *testing.T) {
	for name, parse := range firingIdParsers {
		t.Run(name, func(t *testing.T) {
			mustParse := func(status, firingId string) core.EventIncomingWebhook {
				e, err := parse(status, firingId)
				require.NoError(t, err)
				return e
			}
			first := mustParse("firing", "4b3c68a5-4d6c-4866-a877-207b4fa717d9")
			repeat := mustParse("firing", "4b3c68a5-4d6c-4866-a877-207b4fa717d9")
			resolved := mustParse("resolved", "4b3c68a5-4d6c-4866-a877-207b4fa717d9")
			second := mustParse("firing", "7d891c62-eb5f-4d22-801a-0a32bb31e728")

			assertFiringsSeparated(t, first, repeat, resolved, second)

			// A sender that has no such id (an older template, or a Kibana that renders
			// the variable empty) stays on the alert's one row, as before.
			withoutId := mustParse("firing", "")
			assert.Empty(t, withoutId.FiringKey)
			assert.Equal(t, first.EventId, withoutId.EventId)
		})
	}
}
