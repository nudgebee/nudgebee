package integrations

import (
	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Grafana-via-Zenduty fixture. Shape matches a real captured payload but all
// identifiers are synthetic: ZDFAKE* / GRAFAKE* / all-zero UUID variant.
// The summary is the Alertmanager firing-text format Grafana emits when
// posting to Zenduty's outgoing webhook.
const zendutyGrafanaPayload = `{
  "payload": {
    "event_type": "triggered",
    "incident": {
      "summary": "**Firing**\n\nValue: [no value]\nLabels:\n - alertname = DatasourceNoData\n - datasource_uid = GRAFAKEDS00000001\n - grafana_folder = Alarms\n - ref_id = A\n - rulename = Sample Service Response Time > 2s\n - severity = warning\nAnnotations:\nSource: http://localhost:3000/alerting/grafana/grafakerule0001/view?orgId=1\n",
      "incident_number": 4,
      "creation_date": "2026-05-25T06:06:23Z",
      "status": 1,
      "unique_id": "ZDFAKEINCIDENT00000001",
      "title": "[Grafana] - [FIRING:1] DatasourceNoData Alarms (GRAFAKEDS00000001 A Sample Service Response Time > 2s warning)",
      "incident_key": "ZDFAKEKEY00000000001",
      "service": {
        "name": "Sample Service",
        "unique_id": "00000000-0000-0000-0000-00000000fake"
      },
      "urgency": 1,
      "assigned_to": {
        "username": "test",
        "first_name": "Test",
        "last_name": "User",
        "email": "test@example.com"
      }
    }
  }
}`

// Prometheus alert whose summary happens to carry the Alertmanager firing text.
//
// CAUTION: this shape is NOT what Zenduty's Prometheus integration actually
// sends. Measured over every Zenduty webhook we have ever stored (3,345 rows):
// 0 of 3,272 [Prometheus][...] deliveries carried a Labels: block, while 38 of
// 38 [Grafana]-routed ones did. See zendutyPrometheusNoLabelsPayload for the
// real dev shape. Kept because it still exercises the summary-labels path, which
// is a genuine (Grafana-routed) case — just not this title prefix.
const zendutyPrometheusPayload = `{
  "payload": {
    "event_type": "triggered",
    "incident": {
      "summary": "**Firing**\n\nLabels:\n - alertname = KubePodCrashLooping\n - namespace = payments-prod\n - pod = checkout-api-7f8d9-bbvls\n - deployment = checkout-api\n - service_name = checkout-api\n - severity = critical\nAnnotations:\n - summary = Pod is crash looping\n - description = checkout-api pod has restarted 5 times in the last 10 minutes\nSource: http://prom.example.com/alerts\n",
      "incident_number": 99,
      "creation_date": "2026-05-25T07:00:00Z",
      "status": 1,
      "unique_id": "ZD-PROM-99",
      "title": "[Prometheus][KubePodCrashLooping] - Pod is crash looping.",
      "incident_key": "prom-KubePodCrashLooping-checkout-api",
      "service": {
        "name": "Payments Team",
        "unique_id": "svc-payments"
      },
      "urgency": 1
    }
  }
}`

// Custom integration that doesn't emit Alertmanager-style labels — exercises
// the fallback path. The leak-prevention assertion is the critical one here:
// subject_name must NOT become "Database Team" (Zenduty's service grouping).
const zendutyCustomPayload = `{
  "payload": {
    "event_type": "triggered",
    "incident": {
      "summary": "Free-form text from a custom integration. No labels.",
      "incident_number": 1,
      "creation_date": "2026-05-25T08:00:00Z",
      "status": 1,
      "unique_id": "ZD-999",
      "title": "Disk full on prod-db-1",
      "service": {
        "name": "Database Team",
        "unique_id": "svc-db"
      },
      "urgency": 1
    }
  }
}`

func newZendutyIntegration(t *testing.T) ZenDutyWebhook {
	t.Helper()
	integ, _ := core.GetIntegration(IntegrationZendutyWebhook)
	assert.NotNil(t, integ, "ZenDuty integration should be registered")
	zd, ok := integ.(ZenDutyWebhook)
	assert.True(t, ok, "integration should be a ZenDutyWebhook")
	return zd
}

func newTestCtx() *security.RequestContext {
	return security.NewRequestContextForUserTenant(os.Getenv("TEST_USER"), os.Getenv("TEST_TENANT"), nil, nil, nil)
}

// Test 1: Grafana-via-Zenduty (matches the bug-report payload shape).
// Locks in the fix for all four reported bugs:
//   - subject_name no longer leaks "Sample Service"
//   - fingerprint derived from the alert's identity, not from IncidentKey
//   - RuleId derived from alertname (not the per-incident UniqueID)
//   - inner Alertmanager labels reach Investigation.Labels
func TestZenduty_GrafanaRouted_FixesAllFourBugs(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyGrafanaPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	got := out[0]
	inv := got.Investigation

	// Bug 3: RuleId/RuleName derived from extracted alertname, not incident.UniqueID
	assert.Equal(t, "DatasourceNoData", inv.RuleId, "RuleId should be alertname, not per-incident UniqueID")
	assert.Equal(t, "DatasourceNoData", inv.RuleName)

	// Bug 2: Fingerprint derived from the alert's identity. IncidentKey is NOT
	// used — Zenduty auto-generates it per incident, so keying on it gave every
	// repeat firing its own occurrence chain.
	assert.NotEqual(t, "ZDFAKEKEY00000000001", inv.Fingerprint, "IncidentKey must not become the fingerprint")
	assert.Equal(t, core.CanonicalFingerprint(
		"zenduty", "DatasourceNoData", got.EventSubjectNamespace, got.EventSubjectName,
	), inv.Fingerprint)

	// Bug 4: Inner Alertmanager labels reach Investigation.Labels
	assert.Equal(t, "DatasourceNoData", inv.Labels["alertname"])
	assert.Equal(t, "Sample Service Response Time > 2s", inv.Labels["rulename"])
	assert.Equal(t, "warning", inv.Labels["severity"])
	assert.Equal(t, "Alarms", inv.Labels["grafana_folder"])
	assert.Equal(t, "GRAFAKEDS00000001", inv.Labels["datasource_uid"])
	assert.Contains(t, inv.Labels["source_url"], "grafana/grafakerule0001")

	// Bug 1: Zenduty grouping never leaks via service_name label
	_, hasServiceName := inv.Labels["service_name"]
	assert.False(t, hasServiceName, "service_name label must be absent — leak path into subjectKeys")
	assert.Equal(t, "Sample Service", inv.Labels["nb_zenduty_service_name"], "Zenduty grouping preserved under nb_ prefix")
	assert.Equal(t, "00000000-0000-0000-0000-00000000fake", inv.Labels["nb_zenduty_service_id"])

	// Severity refinement: warning → Medium
	assert.Equal(t, event.EventPriorityMedium, inv.Severity)

	// nb_alert_* normalization wired so buildAlertRuleEvidence has data to render
	assert.Equal(t, "grafana", inv.Labels["nb_alert_source"])
	assert.Equal(t, "DatasourceNoData", inv.Labels["nb_alert_name"])
	assert.Equal(t, "DatasourceNoData", inv.Labels["nb_alert_rule_id"])
	assert.Equal(t, "warning", inv.Labels["nb_alert_severity"])

	// Title rewritten to readable form (rulename wins when annotation_summary absent)
	assert.Equal(t, "Sample Service Response Time > 2s", got.EventTitle)

	// Subject correctly unresolved (no workload-shaped label in this payload).
	// Empty is the right answer per bug report: better than wrong.
	assert.Equal(t, "", got.EventSubjectName)
	assert.Equal(t, "unresolved", inv.Labels["nb_subject_resolution"])

	// Alert-rule evidence card rendered
	foundRuleEvidence := false
	for _, ev := range inv.Evidences {
		if ev.Type != "markdown" {
			continue
		}
		dataMap, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := dataMap["name"].(string); name == "Alert Rule Details" {
			foundRuleEvidence = true
			break
		}
	}
	assert.True(t, foundRuleEvidence, "buildAlertRuleEvidence should append an Alert Rule Details card")
}

// Test 2: Prometheus-via-Zenduty with workload-shaped labels exercises the
// shared resolveSubjectFromLabels prioritized walk (deployment wins).
func TestZenduty_PrometheusRouted_ResolvesSubjectFromLabels(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyPrometheusPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	got := out[0]
	inv := got.Investigation

	// Subject resolved from deployment label (high-priority key in resolveSubjectFromLabels)
	assert.Equal(t, "checkout-api", got.EventSubjectName)
	assert.Equal(t, "payments-prod", got.EventSubjectNamespace)

	// Real upstream service_name from firing labels — NOT Zenduty grouping
	assert.Equal(t, "checkout-api", inv.Labels["service_name"], "upstream service_name from firing labels reaches labels")
	assert.Equal(t, "Payments Team", inv.Labels["nb_zenduty_service_name"], "Zenduty grouping under nb_ prefix")

	// Rule from alertname
	assert.Equal(t, "KubePodCrashLooping", inv.RuleId)
	assert.Equal(t, "KubePodCrashLooping", inv.RuleName)

	// Fingerprint from the resolved alert identity, not IncidentKey
	assert.Equal(t, core.CanonicalFingerprint(
		"zenduty", "KubePodCrashLooping", got.EventSubjectNamespace, got.EventSubjectName,
	), inv.Fingerprint)

	// Severity refinement: critical → High
	assert.Equal(t, event.EventPriorityHigh, inv.Severity)

	// Source classified as prometheus (no grafana_folder/datasource_uid)
	assert.Equal(t, "prometheus", inv.Labels["nb_alert_source"])

	// Title rewritten to annotation_summary (which parseFiringLabels keys as "summary")
	assert.Equal(t, "Pod is crash looping", got.EventTitle)
}

// Test 3: Custom integration without Alertmanager labels — the critical
// regression test proving the service_name leak is plugged in all paths.
func TestZenduty_CustomPayload_PreventsServiceNameLeak(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyCustomPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	got := out[0]
	inv := got.Investigation

	// CRITICAL leak-prevention assertion: service_name label MUST be absent
	// so event/service.go:1683's subjectKeys walk cannot pick it as subject.
	_, hasServiceName := inv.Labels["service_name"]
	assert.False(t, hasServiceName, "service_name MUST be absent — this is the leak the fix prevents")

	// Zenduty grouping safely preserved under nb_ prefix
	assert.Equal(t, "Database Team", inv.Labels["nb_zenduty_service_name"])

	// The title is the alert's identity when the summary has no alertname
	assert.Equal(t, "Disk full on prod-db-1", inv.RuleId)
	assert.Equal(t, core.CanonicalFingerprint("zenduty", "Disk full on prod-db-1", "svc-db"), inv.Fingerprint)

	// Title preserved (no annotation_summary to override with)
	assert.Equal(t, "Disk full on prod-db-1", got.EventTitle)

	// Subject unresolved is correct — better than the wrong-but-stable
	// "Database Team" that the bug originally produced.
	assert.Equal(t, "", got.EventSubjectName)

	// No alert labels to refine severity from, so urgency drives it directly.
	// ZenDuty urgency is binary and 1 = High — the invented 3-level scale used
	// to parse this as Medium, which kept High incidents below the HIGH-only
	// auto-investigation and RCA-writeback gates.
	assert.Equal(t, event.EventPriorityHigh, inv.Severity)
}

// Test 3b: urgency 0 (Low) on a label-less payload maps to Low.
func TestZenduty_CustomPayload_LowUrgencyMapsToLow(t *testing.T) {
	zd := newZendutyIntegration(t)

	lowPayload := strings.Replace(zendutyCustomPayload, `"urgency": 1`, `"urgency": 0`, 1)
	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), lowPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)
	assert.Equal(t, event.EventPriorityLow, out[0].Investigation.Severity)
}

// Test 4: Dedup stability across status transitions — same IncidentKey,
// different event_type, must produce identical fingerprint + RuleId.
// Locks in the fix for "every webhook delivery becomes a new event".
func TestZenduty_DedupStableAcrossStatusTransitions(t *testing.T) {
	zd := newZendutyIntegration(t)
	ctx := newTestCtx()
	acct := os.Getenv("TEST_ACCOUNT")

	triggered, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, zendutyPrometheusPayload)
	assert.NoError(t, err)
	assert.Len(t, triggered, 1)

	// Same payload but flipped to resolved (status=3 = ZenDutyStatusResolved, event_type="resolved")
	resolvedPayload := strings.NewReplacer(
		`"event_type": "triggered"`, `"event_type": "resolved"`,
		`"status": 1`, `"status": 3`,
	).Replace(zendutyPrometheusPayload)

	resolved, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, resolvedPayload)
	assert.NoError(t, err)
	assert.Len(t, resolved, 1)

	// Critical: same fingerprint + RuleId across status transitions.
	// Today (before fix) every webhook delivery would dedup-miss because
	// Fingerprint was empty and RuleId was the per-incident UniqueID.
	assert.Equal(t, triggered[0].Investigation.Fingerprint, resolved[0].Investigation.Fingerprint)
	assert.Equal(t, triggered[0].Investigation.RuleId, resolved[0].Investigation.RuleId)

	// Status should still differ correctly
	assert.Equal(t, event.EventStatusFiring, triggered[0].Investigation.Status)
	assert.Equal(t, event.EventStatusResolved, resolved[0].Investigation.Status)
}

// Test 5: Two separate Zenduty incidents for the same underlying alert must share
// a fingerprint. This is the production shape: Zenduty mints a fresh unique_id AND
// a fresh random incident_key for every incident it raises, so the pair below is
// exactly what two firings of one recurring alert look like on the wire. Keying on
// incident_key put each firing in its own occurrence chain — 81 firings of
// HighP95Latency on one workload came through as 81 distinct fingerprints.
func TestZenduty_RepeatFiringsShareFingerprint(t *testing.T) {
	zd := newZendutyIntegration(t)
	ctx := newTestCtx()
	acct := os.Getenv("TEST_ACCOUNT")

	secondFiring := strings.NewReplacer(
		`"unique_id": "ZD-PROM-99"`, `"unique_id": "ZD-PROM-100"`,
		`"incident_key": "prom-KubePodCrashLooping-checkout-api"`, `"incident_key": "aBcDeFgHiJkLmNoPqRsTuV"`,
	).Replace(zendutyPrometheusPayload)

	first, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, zendutyPrometheusPayload)
	assert.NoError(t, err)
	assert.Len(t, first, 1)

	second, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, secondFiring)
	assert.NoError(t, err)
	assert.Len(t, second, 1)

	assert.Equal(t, first[0].Investigation.Fingerprint, second[0].Investigation.Fingerprint,
		"repeat firings of the same alert must land in one occurrence chain")
	assert.NotEqual(t, "aBcDeFgHiJkLmNoPqRsTuV", second[0].Investigation.Fingerprint,
		"a Zenduty-generated incident_key must never become the fingerprint")
}

// Test 6: IncidentKey survives only for a title that names nothing. A title with a
// name outranks it, because every incident_key Zenduty has sent us is its own random
// per-incident value.
func TestZenduty_NoAlertName_FallsBackToIncidentKey(t *testing.T) {
	zd := newZendutyIntegration(t)

	payload := strings.NewReplacer(
		`"unique_id": "ZD-999",`, `"unique_id": "ZD-999", "incident_key": "caller-supplied-key",`,
		`"title": "Disk full on prod-db-1",`, `"title": "4da76ebecc31ea5b21aa5853e0b9c2b8",`,
	).Replace(zendutyCustomPayload)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), payload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	assert.Equal(t, "", out[0].EventSubjectName, "guard: this payload must not resolve a subject")
	assert.Equal(t, "caller-supplied-key", out[0].Investigation.Fingerprint)
}

// Test 7: the dedup-key precedence, exercised directly. The webhook unit tests
// above cannot reach tier 1 — nb_alert_fingerprint only appears once the raw
// payload has been recovered from Zenduty's API, which needs a live integration.
func TestZendutyFingerprint_Precedence(t *testing.T) {
	amFP := map[string]string{"nb_alert_fingerprint": "000fd06b1274d965"}

	t.Run("upstream Alertmanager fingerprint wins", func(t *testing.T) {
		assert.Equal(t, "000fd06b1274d965",
			zendutyFingerprint(amFP, "HighP95Latency", "nudgebee", "cloud-collector-server", "a title", "svc-1", "zd-key", "zd-uid"))
	})

	// Two sibling alerts on ONE workload, told apart only by a label the resolved
	// subject cannot see. The upstream fingerprint keeps them in separate chains;
	// the canonical fallback below cannot, which is exactly why it is the fallback.
	t.Run("sibling alerts on one workload stay apart", func(t *testing.T) {
		detect := zendutyFingerprint(map[string]string{"nb_alert_fingerprint": "b8d86a653803d8e0"},
			"NBLLMEgressFilterFlagging", "nudgebee", "llm-server", "a title", "svc-1", "", "zd-1")
		redacted := zendutyFingerprint(map[string]string{"nb_alert_fingerprint": "bd0d9149542ad5f3"},
			"NBLLMEgressFilterFlagging", "nudgebee", "llm-server", "a title", "svc-1", "", "zd-2")
		assert.NotEqual(t, detect, redacted)

		merged := zendutyFingerprint(nil, "NBLLMEgressFilterFlagging", "nudgebee", "llm-server", "a title", "svc-1", "", "zd-1")
		assert.Equal(t, merged,
			zendutyFingerprint(nil, "NBLLMEgressFilterFlagging", "nudgebee", "llm-server", "another title", "svc-1", "", "zd-2"),
			"documents the known coarseness of the no-payload fallback: one alertname, one chain")
	})

	t.Run("canonical when no payload was recovered", func(t *testing.T) {
		assert.Equal(t,
			core.CanonicalFingerprint("zenduty", "HighP95Latency", "nudgebee", "cloud-collector-server"),
			zendutyFingerprint(nil, "HighP95Latency", "nudgebee", "cloud-collector-server", "a title", "svc-1", "zd-key", "zd-uid"))
	})

	// Nothing named the alert. Keying on the subject alone put every alert on a
	// workload in one occurrence chain, so the title carries the alert identity and
	// the Zenduty service anchors it.
	t.Run("title identifies the alert when nothing else does", func(t *testing.T) {
		rollout := zendutyFingerprint(nil, "", "", "redis-replicas", "Rollout stuck", "svc-1", "zd-key-1", "zd-uid-1")
		latency := zendutyFingerprint(nil, "", "", "redis-replicas", "High latency", "svc-1", "zd-key-2", "zd-uid-2")
		assert.NotEqual(t, rollout, latency,
			"two different alerts on one workload must not share an occurrence chain")

		repeat := zendutyFingerprint(nil, "", "", "redis-replicas", "Rollout stuck", "svc-1", "zd-key-3", "zd-uid-3")
		assert.Equal(t, rollout, repeat,
			"repeat firings still share a chain — neither incident_key nor unique_id may leak in")
	})

	t.Run("title key does not depend on the resolved subject", func(t *testing.T) {
		assert.Equal(t,
			zendutyFingerprint(nil, "", "", "", "Rollout stuck", "svc-1", "zd-key-1", "zd-uid-1"),
			zendutyFingerprint(nil, "", "", "guessed-subject", "Rollout stuck", "svc-1", "zd-key-2", "zd-uid-2"),
			"a subject the LLM resolved on one firing only must not split the chain")
	})

	t.Run("one title in two services stays apart", func(t *testing.T) {
		assert.NotEqual(t,
			zendutyFingerprint(nil, "", "", "", "Rollout stuck", "svc-1", "", "zd-uid-1"),
			zendutyFingerprint(nil, "", "", "", "Rollout stuck", "svc-2", "", "zd-uid-2"))
	})

	t.Run("repeat firings share a key at every tier", func(t *testing.T) {
		// Same alert, two incidents: Zenduty mints a fresh unique_id and a fresh
		// random incident_key for each. Neither may leak into the key.
		a := zendutyFingerprint(amFP, "HighP95Latency", "nudgebee", "svc", "a title", "svc-1", "key-a", "uid-a")
		b := zendutyFingerprint(amFP, "HighP95Latency", "nudgebee", "svc", "a title", "svc-1", "key-b", "uid-b")
		assert.Equal(t, a, b)

		c := zendutyFingerprint(nil, "HighP95Latency", "nudgebee", "svc", "a title", "svc-1", "key-a", "uid-a")
		d := zendutyFingerprint(nil, "HighP95Latency", "nudgebee", "svc", "a title", "svc-1", "key-b", "uid-b")
		assert.Equal(t, c, d)
	})

	t.Run("incident_key only when the title names nothing", func(t *testing.T) {
		assert.Equal(t, "zd-key", zendutyFingerprint(nil, "", "", "", "", "svc-1", "zd-key", "zd-uid"))
	})

	t.Run("unique_id is the last resort", func(t *testing.T) {
		assert.Equal(t, "zd-uid", zendutyFingerprint(nil, "", "", "", "", "svc-1", "", "zd-uid"))
	})
}

// Regression: a title that names nothing leaves only incident.UniqueID, which
// Zenduty generates fresh per incident — registering it as an event type mints
// one event_rules row per firing (397 junk rows on dev before this guard).
// See event.LabelUnstableAggregationKey.
func TestZenduty_NoAlertName_FlagsUnstableAggregationKey(t *testing.T) {
	zd := newZendutyIntegration(t)

	payload := strings.Replace(zendutyCustomPayload,
		`"title": "Disk full on prod-db-1",`, `"title": "4da76ebecc31ea5b21aa5853e0b9c2b8",`, 1)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), payload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	inv := out[0].Investigation
	assert.Equal(t, "ZD-999", inv.RuleId, "guard: this payload must fall back to the incident id")
	assert.Equal(t, "true", inv.Labels[event.LabelUnstableAggregationKey],
		"per-incident rule id must be flagged so event-type registration skips it")
}

// The mirror of the above: when an alertname IS recovered the rule id is a real
// alert identity, shared across firings, and must NOT be flagged — otherwise the
// guard would suppress legitimate event-type registration.
func TestZenduty_WithAlertIdentity_DoesNotFlagUnstableAggregationKey(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyPrometheusPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	inv := out[0].Investigation
	assert.Equal(t, "KubePodCrashLooping", inv.RuleId, "guard: this payload must resolve a real alertname")
	assert.NotContains(t, inv.Labels, event.LabelUnstableAggregationKey)
}

// The shape Zenduty's Prometheus integration ACTUALLY delivers: a one-line
// summary rendered from the alert's summary annotation, with the Alertmanager
// label block dropped entirely. Structure copied from a real dev delivery
// (incident fjtuytA7jxKNH2wCHVfFny, 2026-08-31); identifiers synthesised.
//
// This is the overwhelmingly common case — 3,272 of 3,345 stored Zenduty
// webhooks — and it was the one shape no fixture covered, which is why the
// enrichment-failure path shipped unguarded.
const zendutyPrometheusNoLabelsPayload = `{
  "payload": {
    "event_type": "triggered",
    "incident": {
      "summary": "High error rate for app-dev in nudgebee",
      "incident_number": 1674,
      "creation_date": "2026-08-31T04:05:25.873290Z",
      "status": 1,
      "unique_id": "ZDFAKEINCIDENT00000002",
      "title": "[Prometheus][ApplicationAPIFailures] - High error rate for app-dev in nudgebee",
      "incident_key": "ZDFAKEKEY00000000002",
      "service": {
        "name": "Platform Team",
        "unique_id": "00000000-0000-0000-0000-00000000fake"
      },
      "urgency": 1
    }
  }
}`

// Reproduces the dev failure: Zenduty's Prometheus integration sends no labels and
// the API enrichment that would recover them is unavailable (rate limited in dev,
// absent in this unit test). The title names the alert, so the firing lands on the
// same rule the API path produces, and the title text stays for subject resolution.
func TestZenduty_RealPrometheusShape_NoLabels_RuleFromTitle(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyPrometheusNoLabelsPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	inv := out[0].Investigation
	assert.Empty(t, inv.Labels["alertname"], "guard: this shape carries no Alertmanager labels")
	assert.Equal(t, "ApplicationAPIFailures", inv.RuleId)
	assert.Empty(t, inv.Labels[event.LabelUnstableAggregationKey])
	assert.Contains(t, out[0].EventTitle, "High error rate", "the title text is what names the workload")
}

// A run that could not reach Zenduty's API must say so on the alert. The
// LLM then sees nothing but a title, and a generic title ("Deployment rollout is
// not progressing.") names no workload — so its answer is a guess that must not
// be promoted to a learned title→service mapping. On dev one throttled webhook
// on 2026-08-31 taught the tenant that KubeDeploymentRolloutStuck means
// redis-replicas (a StatefulSet, which cannot even have a Deployment rollout),
// and every firing for the next nine days reused it without asking again.
func TestZenduty_EnrichmentUnavailable_IsFlaggedForTheLearnGuard(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyPrometheusNoLabelsPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	inv := out[0].Investigation
	assert.Empty(t, inv.Labels["alertname"], "guard: this shape carries no Alertmanager labels")
	assert.Equal(t, "true", inv.Labels[LabelZendutyEnrichUnavailable],
		"no API enrichment ran, so a guessed subject must not be learned")
}

// An alert from a source with no Alertmanager labels. The shape follows an in-house
// alerting system that posts plain text to Zenduty; all names are synthetic.
const zendutyPlainTextPayload = `{
  "payload": {
    "event_type": "triggered",
    "incident": {
      "summary": "BreachTime: Sat Nov 22 03:33:04 IST 2025\nBreachedChecks:\nOK: Conversion percentage :37.3 for init count :151.2\nVariables:\nsuccess_count_10m: 56.4\n\nDashboard",
      "incident_number": 7001,
      "creation_date": "2025-11-21T22:03:04Z",
      "status": 1,
      "unique_id": "ZDFAKEPLAINTEXT0000001",
      "incident_key": "aBcDeFgHiJkLmNoPqRsTuV",
      "title": "[OK] Card_Conversion_east",
      "service": {
        "name": "Payments Team",
        "unique_id": "svc-payments"
      },
      "urgency": 1
    }
  }
}`

// The acceptance shape: firings of one rule, each with fresh Zenduty ids and with a
// different state marker, land on one readable rule and one occurrence chain.
func TestZenduty_PlainTextSource_RepeatFiringsShareOneRule(t *testing.T) {
	zd := newZendutyIntegration(t)
	ctx := newTestCtx()
	acct := os.Getenv("TEST_ACCOUNT")

	first, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, zendutyPlainTextPayload)
	assert.NoError(t, err)
	assert.Len(t, first, 1)

	second, err := zd.ProcessEventWebook(ctx, []core.IntegrationConfigValue{}, acct, strings.NewReplacer(
		`"unique_id": "ZDFAKEPLAINTEXT0000001"`, `"unique_id": "ZDFAKEPLAINTEXT0000002"`,
		`"incident_key": "aBcDeFgHiJkLmNoPqRsTuV"`, `"incident_key": "zYxWvUtSrQpOnMlKjIhGfE"`,
		`"title": "[OK] Card_Conversion_east"`, `"title": "[WARNING] Card_Conversion_east"`,
	).Replace(zendutyPlainTextPayload))
	assert.NoError(t, err)
	assert.Len(t, second, 1)

	assert.Equal(t, "Card_Conversion_east", first[0].Investigation.RuleId)
	assert.Equal(t, "Card_Conversion_east", first[0].Investigation.RuleName)
	assert.Equal(t, first[0].Investigation.RuleId, second[0].Investigation.RuleId)
	assert.Equal(t, first[0].Investigation.Fingerprint, second[0].Investigation.Fingerprint)
	assert.Empty(t, first[0].Investigation.Labels[event.LabelUnstableAggregationKey],
		"a stable rule must register as an event type")
}

// [OK] on an open incident is a state marker, not a recovery: status comes from the
// incident, and the marker must not reach the title the LLM and the UI read.
func TestZenduty_OKMarkerIsNotARecovery(t *testing.T) {
	zd := newZendutyIntegration(t)

	out, err := zd.ProcessEventWebook(newTestCtx(), []core.IntegrationConfigValue{}, os.Getenv("TEST_ACCOUNT"), zendutyPlainTextPayload)
	assert.NoError(t, err)
	assert.Len(t, out, 1)

	assert.Equal(t, event.EventStatusFiring, out[0].Investigation.Status)
	assert.Equal(t, "Card_Conversion_east", out[0].EventTitle)
}

func TestZendutyTitleIdentity(t *testing.T) {
	cases := []struct {
		name, title, display, key string
	}{
		{"state marker", "[OK] Card_Conversion_east", "Card_Conversion_east", "Card_Conversion_east"},
		{"severity marker", "[SEV0] consumer_lag__east", "consumer_lag__east", "consumer_lag__east"},
		{"stacked markers", "[P1] [Triggered] Disk full", "Disk full", "Disk full"},
		{"alertmanager marker", "[FIRING:3] Disk full", "Disk full", "Disk full"},
		{"lower case marker", "[warning] Disk full", "Disk full", "Disk full"},
		{"name bracket stays", "[P0-Android] page fetch failures", "[P0-Android] page fetch failures", "[P0-Android] page fetch failures"},
		{"embedded bracket stays", "query deviated on '[P0-Android] page fetch", "query deviated on '[P0-Android] page fetch", "query deviated on '[P0-Android] page fetch"},
		{"decimal and percent masked", "CPU at 97.3% on web-1", "CPU at 97.3% on web-1", "CPU at # on web-1"},
		{"whole percent masked", "Disk 91% full", "Disk 91% full", "Disk # full"},
		{"uuid masked", "Job 123e4567-e89b-12d3-a456-426614174000 failed", "Job 123e4567-e89b-12d3-a456-426614174000 failed", "Job # failed"},
		{"long hex masked", "Trace abcdef0123456789ab slow", "Trace abcdef0123456789ab slow", "Trace # slow"},
		{"host and ip kept", "Name|host-20077386|192.0.2.10", "Name|host-20077386|192.0.2.10", "Name|host-20077386|192.0.2.10"},
		{"name digits kept", "Dip_Day_CH2", "Dip_Day_CH2", "Dip_Day_CH2"},
		{"only an id", "4da76ebecc31ea5b21aa5853e0b9c2b8", "4da76ebecc31ea5b21aa5853e0b9c2b8", ""},
		{"only a marker", "[OK]", "", ""},
		{"empty", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			display, key := zendutyTitleIdentity(tc.title)
			assert.Equal(t, tc.display, display)
			assert.Equal(t, tc.key, key)
		})
	}
}
