package integrations

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

// Zenduty's outgoing webhook (vmalert/Prometheus/...) often omits the
// Alertmanager labels block, leaving just a one-line summary + title. The
// underlying alert object on Zenduty's REST API exposes two extra fields the
// webhook doesn't:
//
//   - entity_id              : clean alertname for the Alertmanager family (e.g.
//     "KubeDeploymentReplicasMismatch"); see zendutyEntityIDIsAlertName for others
//   - integration_object.name: upstream source name (e.g. "vmalert", "Grafana")
//
// We fetch /api/incidents/{id}/alerts/ and merge those into alert.Labels.
// Best-effort: any API failure falls through silently — the webhook still
// processes with what it has.
//
// The raw Alertmanager body (commonLabels/annotations/generatorURL) is NOT on
// any documented endpoint — /incidents/{id}/alerts/ has no payload field and
// /incidents/{id}/alerts/{alert_id}/ is a 404. It is reachable through an
// undocumented v2 endpoint that returns a presigned S3 URL:
//
//	GET /api/v2/incidents/get_alert_payload/alert_payload/
//	      {account}/{team}/{service}/{integration}/{Y}/{M}/{D}/{alert_id}.json/
//	  -> {"url": "https://zenduty-alerts.s3.amazonaws.com/... (1h expiry)"}
//
// It authorizes with the same API token (a browser session is NOT required).
// Every path component is derivable: team/service/integration come from the
// alerts response above, the date from the alert's creation_date (UTC, and
// NOT zero-padded), and the account from /api/account/teams/.
//
// Being undocumented, this can break without notice — every step fails soft and
// the webhook still processes with whatever it already had.

// LabelZendutyEnrichUnavailable marks an alert whose API enrichment did not run
// — throttled, no API key, no resolvable tenant, or the incident carried no
// alert objects. The alert then reaches subject resolution with nothing but its
// title, which is exactly when a guessed subject must not be promoted to a
// learned mapping (see the LearnSubjectMapping call in zenduty_webhook.go).
// Absent means enrichment ran: either it fetched, or the summary already carried
// the labels it would have fetched.
const LabelZendutyEnrichUnavailable = "nb_zenduty_enrich_unavailable"

const zendutyEnrichCacheNamespace = "zenduty_alert_enrichment"
const zendutyEnrichCacheTTL = 30 * time.Minute
const zendutyEnrichAPITimeout = 10 * time.Second

// Retry policy for the Zenduty hops. Zenduty publishes a per-second AND a
// per-minute quota per endpoint, and the alerts API we lean on hardest is the
// tightest of them at 1/sec, 20/min. A 429 off the one-second bucket clears in
// about a second, so abandoning the call on the first refusal throws away labels
// a short pause would have recovered — Zenduty's own guidance is to retry with
// requests spaced out. Only throttling and server-side failures are retried
// (see zendutyRetryable), the delay is capped, and the whole enrichment shares
// one budget (zendutyEnrichBudget) so a struggling API cannot hold the webhook
// consumer for the sum of every hop's retries.
const zendutyRetryAttempts = 3
const zendutyRetryMaxDelay = 5 * time.Second

// zendutyEnrichBudget bounds the wall-clock one enrichment may spend on Zenduty.
// A single enrichment makes up to four sequential calls — alerts, teams, payload
// URL, payload object — each with its own timeout and its own retries. Without a
// shared budget, an account that is only marginally throttled (every call
// succeeding on its last attempt) would hold the webhook consumer for the sum of
// all four. The budget is advisory: it stops further retries, never a request
// already in flight, so the real ceiling is the budget plus one request timeout.
const zendutyEnrichBudget = 15 * time.Second

// zendutyRetryBaseDelay is a var (not a const) so tests can shrink it — the real
// value deliberately exceeds Zenduty's one-second bucket.
var zendutyRetryBaseDelay = 1200 * time.Millisecond

// Rate-limit breaker, for when the retries above still come back throttled.
// Zenduty throttles per account, so a 429 on one incident means the next
// incident's call is throttled too — without this, every webhook delivery
// re-hammers an endpoint we already know is refusing us, and the enrichment
// cache never helps because it is only written on success.
//
// The cooldown is scaled to the quota that is actually breached. Exhausting the
// retries means we are up against the per-minute bucket (20/min on the alerts
// API), which refills continuously — so pause for tens of seconds, not minutes.
// The old 5-minute cooldown (1-minute floor) answered a limit measured in
// seconds by going blind for an entire alert storm, which is when the labels
// matter most. Retry-After still wins when the response carries a usable one,
// clamped to [zendutyRateLimitMinCooldown, zendutyEnrichCacheTTL] — the upper
// bound keeps the entry within the namespace's own expiration.
const zendutyRateLimitKeyPrefix = "ratelimit:"
const zendutyRateLimitCooldown = 30 * time.Second
const zendutyRateLimitMinCooldown = 5 * time.Second

// zendutyAPIBaseURL is the base URL used by enrichment fetches. Package-level
// var (not const) so tests can swap it for an httptest.Server URL.
var zendutyAPIBaseURL = ZenDutyDefaultURL

// zendutyPayloadBaseURL hosts the undocumented alert-payload endpoint. Separate
// var because it sits under /api/v2 rather than the documented /api root, and so
// tests can point it at an httptest.Server.
var zendutyPayloadBaseURL = "https://www.zenduty.com/api/v2"

// zendutyBaseURLs returns the API and alert-payload bases for the account's
// configured host (EU accounts live on a regional domain such as
// imr.eu.xurrent.com). A blank host keeps the package defaults.
func zendutyBaseURLs(rawURL string) (apiBase, payloadBase string) {
	if strings.TrimSpace(rawURL) == "" {
		return zendutyAPIBaseURL, zendutyPayloadBaseURL
	}
	apiBase = NormalizeZenDutyURL(rawURL)
	return apiBase, apiBase + "/v2"
}

func init() {
	common.CacheCreateNamespace(zendutyEnrichCacheNamespace,
		common.CacheNamespaceWithExpiration(zendutyEnrichCacheTTL),
		common.CacheNamespaceWithMaxEntries(5000),
	)
}

// zendutyEnrichResult is what we extract from the alerts API and cache.
type zendutyEnrichResult struct {
	EntityID            string `json:"entity_id,omitempty"`
	IntegrationName     string `json:"integration_name,omitempty"`
	IntegrationUniqueID string `json:"integration_id,omitempty"`
	// PayloadLabels is the raw Alertmanager label set recovered from the
	// alert-payload endpoint, already flattened into the same key vocabulary
	// parseFiringLabels produces for PagerDuty.
	PayloadLabels map[string]string `json:"payload_labels,omitempty"`
	// PayloadSchema is azureCommonAlertSchemaID when the stored payload was an
	// Azure Monitor alert, empty for Alertmanager. It decides merge precedence in
	// applyZendutyEnrichResult.
	PayloadSchema string `json:"payload_schema,omitempty"`
}

// zendutyAlert is the subset of an alert object we consume from
// /incidents/{id}/alerts/. The list serializer is the full object — there is no
// per-alert detail view.
type zendutyAlert struct {
	UniqueID          string `json:"unique_id"`
	EntityID          string `json:"entity_id"`
	Summary           string `json:"summary"`
	CreationDate      string `json:"creation_date"`
	IntegrationObject struct {
		Name     string `json:"name"`
		UniqueID string `json:"unique_id"`
		Team     string `json:"team"`
		Service  string `json:"service"`
	} `json:"integration_object"`
}

// enrichWithZendutyAPI fills missing fields on alert.Labels from Zenduty's
// REST API. Skipped when no Zenduty integration is configured for the tenant or
// when the API call fails. Cached per (tenant, incidentID, summary) for 30
// minutes — the summary participates because a collated incident holds several
// alerts and the summary is what identifies which one this webhook is about.
//
// incidentSummary is the webhook's incident.summary; it selects the matching
// alert out of a collated incident (see selectZendutyAlert).
func enrichWithZendutyAPI(sc *security.RequestContext, alert *core.EventIncomingWebhookInvestigation, incidentID, incidentSummary string) {
	if incidentID == "" || alert == nil {
		return
	}
	if alert.Labels == nil {
		alert.Labels = map[string]string{}
	}

	// The webhook summary already carried an Alertmanager labels block (the
	// Grafana-routed shape), so parseFiringLabels has given us everything the
	// API would. Nothing to fetch.
	if alert.Labels["alertname"] != "" && alert.Labels["nb_alert_source"] != "" {
		return
	}
	hadSummaryLabels := alert.Labels["alertname"] != ""

	secCtx := sc.GetSecurityContext()
	if secCtx == nil {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		return
	}
	tenantId := secCtx.GetTenantId()
	if tenantId == "" {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		return
	}

	cacheKey := fmt.Sprintf("%s:%s:%d", tenantId, incidentID, hashString(incidentSummary))

	// Cache lookup
	if data, hit := common.CacheGet(zendutyEnrichCacheNamespace, cacheKey); hit {
		var cached zendutyEnrichResult
		if err := json.Unmarshal(data, &cached); err == nil {
			applyZendutyEnrichResult(alert, cached)
			return
		}
	}

	// Zenduty throttles per account: while a cooldown from an earlier 429 is
	// open, every call would be refused too. Skip without spending the request.
	if zendutyRateLimited(tenantId) {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		sc.GetLogger().Debug("zendutywebhook: API enrichment skipped (rate-limit cooldown open)",
			"incident", incidentID)
		return
	}

	apiKey, rawURL, err := getZendutyAPIKey(sc, tenantId)
	if err != nil {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		sc.GetLogger().Debug("zendutywebhook: API enrichment skipped (no API key)",
			"incident", incidentID, "error", err)
		return
	}

	apiBase, payloadBase := zendutyBaseURLs(rawURL)
	deadline := time.Now().Add(zendutyEnrichBudget)
	alerts, err := fetchZendutyAlertsForIncident(apiBase, incidentID, apiKey, deadline)
	if err != nil {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		if httpErr, limited := isRateLimited(err); limited {
			noteZendutyRateLimit(sc, tenantId, httpErr)
		}
		sc.GetLogger().Warn("zendutywebhook: alerts API fetch failed, continuing with webhook data",
			"incident", incidentID, "error", err)
		return
	}

	selected, ok := selectZendutyAlert(alerts, incidentSummary)
	if !ok {
		alert.Labels[LabelZendutyEnrichUnavailable] = "true"
		return
	}

	result := zendutyEnrichResult{
		EntityID:            selected.EntityID,
		IntegrationName:     selected.IntegrationObject.Name,
		IntegrationUniqueID: selected.IntegrationObject.UniqueID,
	}

	// Recover the raw Alertmanager labels. Skipped when the webhook summary
	// already carried them, since they'd only be a non-clobber no-op.
	if !hadSummaryLabels {
		labels, schema, payloadErr := fetchZendutyAlertPayloadLabels(sc, selected, tenantId, apiKey, apiBase, payloadBase, deadline)
		if payloadErr != nil {
			if httpErr, limited := isRateLimited(payloadErr); limited {
				noteZendutyRateLimit(sc, tenantId, httpErr)
			}
			sc.GetLogger().Debug("zendutywebhook: alert payload unavailable, falling back to summary parsing",
				"incident", incidentID, "alert", selected.UniqueID, "error", payloadErr)
		} else {
			result.PayloadLabels = labels
			result.PayloadSchema = schema
		}
	}

	if data, marshalErr := json.Marshal(result); marshalErr == nil {
		if setErr := common.CacheSet(zendutyEnrichCacheNamespace, cacheKey, data); setErr != nil {
			sc.GetLogger().Debug("zendutywebhook: failed to cache enrich result",
				"incident", incidentID, "error", setErr)
		}
	}

	applyZendutyEnrichResult(alert, result)
}

// selectZendutyAlert picks the alert a webhook is about. Zenduty collates
// multiple alerts into one incident (service `collation`), and the alerts API
// returns them newest-first — so the previous Results[0] could name a different
// alert, on a different workload, than the webhook that triggered processing.
// The incident summary is what disambiguates: Zenduty sets it from the alert
// that raised the incident. Falls back to the newest alert when nothing matches.
func selectZendutyAlert(alerts []zendutyAlert, incidentSummary string) (zendutyAlert, bool) {
	if len(alerts) == 0 {
		return zendutyAlert{}, false
	}
	if incidentSummary != "" {
		for _, a := range alerts {
			if a.Summary == incidentSummary {
				return a, true
			}
		}
	}
	return alerts[0], true
}

// hashString is a small non-cryptographic hash used only to keep cache keys
// bounded when the incident summary participates in the key.
func hashString(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// applyZendutyEnrichResult merges the API-derived fields into alert.Labels
// using non-clobber semantics — values already present from the webhook
// summary always win.
func applyZendutyEnrichResult(alert *core.EventIncomingWebhookInvestigation, r zendutyEnrichResult) {
	if alert.Labels == nil {
		alert.Labels = map[string]string{}
	}

	// For an Azure Monitor payload the alerts API's entity_id is an md5 of the
	// per-instance alertId and the integration name is whatever the user called
	// it, so the payload's own rule name and source must beat both. Merging the
	// payload first gives it that precedence while webhook-summary values still
	// win. Alertmanager payloads keep the original order below.
	azurePayload := r.PayloadSchema == azureCommonAlertSchemaID
	if azurePayload {
		mergePayloadLabels(alert.Labels, r.PayloadLabels)
	}

	if r.EntityID != "" {
		if alert.Labels["alertname"] == "" && zendutyEntityIDIsAlertName(r.IntegrationName) {
			alert.Labels["alertname"] = r.EntityID
		}
		if alert.Labels["nb_alert_entity_id"] == "" {
			alert.Labels["nb_alert_entity_id"] = r.EntityID
		}
	}

	if r.IntegrationName != "" {
		if alert.Labels["nb_alert_source"] == "" {
			alert.Labels["nb_alert_source"] = normalizeZendutyIntegrationName(r.IntegrationName)
		}
		if alert.Labels["nb_zenduty_integration_name"] == "" {
			alert.Labels["nb_zenduty_integration_name"] = r.IntegrationName
		}
	}

	if r.IntegrationUniqueID != "" && alert.Labels["nb_zenduty_integration_id"] == "" {
		alert.Labels["nb_zenduty_integration_id"] = r.IntegrationUniqueID
	}

	// Raw Alertmanager labels last, still non-clobber: anything already derived
	// from the webhook summary or from entity_id above stays authoritative.
	if !azurePayload {
		mergePayloadLabels(alert.Labels, r.PayloadLabels)
	}
	if len(r.PayloadLabels) > 0 {
		alert.Labels["nb_zenduty_payload_recovered"] = "true"
	}
}

// zendutyEntityIDIsAlertName reports whether an integration's entity_id names the
// alert. Only the Alertmanager family does. Elsewhere it is whatever the sender
// chose or Zenduty generated, Azure's being an md5 of the per-instance alert id, so
// as a rule name it can differ on every firing. Those alerts take their name from
// the stored payload or the incident title instead.
func zendutyEntityIDIsAlertName(integrationName string) bool {
	name := strings.ToLower(integrationName)
	for _, family := range []string{"prometheus", "alertmanager", "vmalert", "victoriametrics", "grafana", "signoz"} {
		if strings.Contains(name, family) {
			return true
		}
	}
	return false
}

// mergePayloadLabels copies payload labels into dst without overwriting any key
// dst already holds.
func mergePayloadLabels(dst, payload map[string]string) {
	for k, v := range payload {
		if v != "" && dst[k] == "" {
			dst[k] = v
		}
	}
}

// normalizeZendutyIntegrationName maps Zenduty's integration_object.name strings
// (which mirror upstream monitoring product names) to the canonical
// nb_alert_source vocabulary used by buildAlertRuleEvidence.
func normalizeZendutyIntegrationName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "vmalert", "victoriametrics", "prometheus", "alertmanager":
		return "prometheus"
	case "grafana":
		return "grafana"
	case "signoz", "signoz alert manager":
		return "signoz"
	case "chronosphere":
		return "chronosphere"
	case "aws cloudwatch", "cloudwatch", "aws":
		return "aws"
	case "azure monitor", "azure":
		return "azure"
	case "datadog":
		return "datadog"
	case "newrelic", "new relic":
		return "newrelic"
	case "dynatrace":
		return "dynatrace"
	case "splunk":
		return "splunk"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// zendutyHTTPError is a non-200 response from a Zenduty endpoint. It carries the
// status and any throttling hints the response advertised, so callers can both
// detect a 429 and log what Zenduty actually told us about the limit — the
// question "is this a burst limit we can back off from, or a plan quota we
// cannot" is unanswerable without those headers.
type zendutyHTTPError struct {
	What       string
	StatusCode int
	RetryAfter time.Duration
	RateLimit  map[string]string
	Body       string
}

func (e *zendutyHTTPError) Error() string {
	return fmt.Sprintf("%s returned %d: %s", e.What, e.StatusCode, e.Body)
}

// zendutyPayloadObjectCall labels the presigned-S3 fetch. It is the one hop that
// does not hit Zenduty, so a 429 there is Amazon throttling the object read and
// must not open a Zenduty-wide cooldown.
const zendutyPayloadObjectCall = "zenduty alert payload object"

// isRateLimited reports whether err is a Zenduty 429 anywhere in its chain.
func isRateLimited(err error) (*zendutyHTTPError, bool) {
	var httpErr *zendutyHTTPError
	if errors.As(err, &httpErr) &&
		httpErr.StatusCode == http.StatusTooManyRequests &&
		httpErr.What != zendutyPayloadObjectCall {
		return httpErr, true
	}
	return nil, false
}

// zendutyThrottleHints extracts Retry-After and any RateLimit-family headers.
// Vendors spell these inconsistently (X-RateLimit-Remaining, RateLimit-Reset,
// ...), so match on the canonical name containing "ratelimit" rather than
// guessing an exact set.
func zendutyThrottleHints(header http.Header) (time.Duration, map[string]string) {
	var retryAfter time.Duration
	if raw := header.Get("Retry-After"); raw != "" {
		if seconds, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && seconds > 0 {
			retryAfter = time.Duration(seconds) * time.Second
		}
	}

	hints := map[string]string{}
	for name, values := range header {
		if strings.Contains(strings.ToLower(name), "ratelimit") && len(values) > 0 {
			hints[name] = values[0]
		}
	}
	return retryAfter, hints
}

// zendutyRateLimited reports whether the tenant is inside a rate-limit cooldown.
func zendutyRateLimited(tenantId string) bool {
	_, hit := common.CacheGet(zendutyEnrichCacheNamespace, zendutyRateLimitKeyPrefix+tenantId)
	return hit
}

// noteZendutyRateLimit opens the cooldown for a tenant after a 429, and logs the
// throttling hints Zenduty returned so the limit can be characterised.
func noteZendutyRateLimit(sc *security.RequestContext, tenantId string, httpErr *zendutyHTTPError) {
	cooldown := zendutyRateLimitCooldown
	if httpErr.RetryAfter > 0 {
		cooldown = httpErr.RetryAfter
	}
	cooldown = max(zendutyRateLimitMinCooldown, min(cooldown, zendutyEnrichCacheTTL))

	sc.GetLogger().Warn("zendutywebhook: rate limited by Zenduty, pausing API enrichment",
		"what", httpErr.What, "cooldown", cooldown.String(),
		"retry_after", httpErr.RetryAfter.String(), "rate_limit_headers", httpErr.RateLimit)

	if err := common.CacheSet(zendutyEnrichCacheNamespace, zendutyRateLimitKeyPrefix+tenantId,
		[]byte("1"), common.CacheSetWithExpiration(cooldown)); err != nil {
		sc.GetLogger().Debug("zendutywebhook: failed to record rate-limit cooldown", "error", err)
	}
}

// zendutyGet performs an authenticated GET and returns the body on HTTP 200,
// retrying the attempts that are worth repeating (see zendutyRetryable).
// Pass an empty apiKey for presigned URLs, which must NOT carry an auth header.
// deadline bounds the retries (see zendutyEnrichBudget); a zero deadline means
// no budget, which is what the unit tests use to exercise the full retry ladder.
func zendutyGet(url, apiKey, what string, deadline time.Time) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= zendutyRetryAttempts; attempt++ {
		bodyBytes, err := zendutyGetOnce(url, apiKey, what)
		if err == nil {
			return bodyBytes, nil
		}
		lastErr = err
		if attempt == zendutyRetryAttempts || !zendutyRetryable(err) {
			break
		}
		delay := zendutyRetryDelay(err, attempt)
		if !deadline.IsZero() && time.Now().Add(delay).After(deadline) {
			break
		}
		time.Sleep(delay)
	}
	return nil, lastErr
}

// zendutyRetryable reports whether err is worth another attempt. Throttling and
// server-side failures are transient; every other status is not — Zenduty
// answers 401/404 when an integration is disabled or missing, and repeating
// those would only spend the next second's quota on the same refusal. Transport
// errors and timeouts are left alone too: the call already waits
// zendutyEnrichAPITimeout, and tripling that delays the webhook far more than
// the enrichment is worth.
func zendutyRetryable(err error) bool {
	var httpErr *zendutyHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= http.StatusInternalServerError
}

// zendutyRetryDelay spaces the next attempt: Zenduty's own Retry-After when it
// sends a usable one, otherwise a linear back-off off the one-second bucket.
// Capped at zendutyRetryMaxDelay — once attempts run out the caller still falls
// through to the un-enriched path, so waiting longer buys nothing.
func zendutyRetryDelay(err error, attempt int) time.Duration {
	var httpErr *zendutyHTTPError
	if errors.As(err, &httpErr) && httpErr.RetryAfter > 0 {
		return min(httpErr.RetryAfter, zendutyRetryMaxDelay)
	}
	return min(time.Duration(attempt)*zendutyRetryBaseDelay, zendutyRetryMaxDelay)
}

// zendutyGetOnce is a single unretried GET attempt.
func zendutyGetOnce(url, apiKey, what string) ([]byte, error) {
	options := []common.HttpOption{common.HttpWithTimeout(zendutyEnrichAPITimeout)}
	if apiKey != "" {
		options = append(options, common.HttpWithHeaders(map[string]string{
			"Authorization": "Token " + apiKey,
			"Content-Type":  "application/json",
		}))
	}

	resp, err := common.HttpGet(url, options...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", what, err)
	}
	if resp.StatusCode != http.StatusOK {
		retryAfter, rateLimit := zendutyThrottleHints(resp.Header)
		return nil, &zendutyHTTPError{
			What:       what,
			StatusCode: resp.StatusCode,
			RetryAfter: retryAfter,
			RateLimit:  rateLimit,
			Body:       truncate(string(bodyBytes), 300),
		}
	}
	return bodyBytes, nil
}

// fetchZendutyAlertsForIncident calls GET /api/incidents/{id}/alerts/ and returns
// every alert on the incident. A collated incident holds more than one, so the
// caller selects (see selectZendutyAlert) rather than assuming the first.
func fetchZendutyAlertsForIncident(apiBase, incidentID, apiKey string, deadline time.Time) ([]zendutyAlert, error) {
	url := fmt.Sprintf("%s/incidents/%s/alerts/", apiBase, incidentID)
	bodyBytes, err := zendutyGet(url, apiKey, "zenduty alerts API", deadline)
	if err != nil {
		return nil, err
	}

	var payload struct {
		Results []zendutyAlert `json:"results"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal alerts response: %w", err)
	}
	return payload.Results, nil
}

// fetchZendutyAccountID resolves the account that owns a team, via
// GET /api/account/teams/. Cached per (tenant, team) — the mapping never changes.
func fetchZendutyAccountID(sc *security.RequestContext, tenantId, teamID, apiKey, apiBase string, deadline time.Time) (string, error) {
	if teamID == "" {
		return "", errors.New("no team id on alert integration")
	}

	cacheKey := "account:" + tenantId + ":" + teamID
	if data, hit := common.CacheGet(zendutyEnrichCacheNamespace, cacheKey); hit && len(data) > 0 {
		return string(data), nil
	}

	bodyBytes, err := zendutyGet(apiBase+"/account/teams/", apiKey, "zenduty teams API", deadline)
	if err != nil {
		return "", err
	}

	var teams []struct {
		UniqueID string `json:"unique_id"`
		Account  string `json:"account"`
	}
	if err := json.Unmarshal(bodyBytes, &teams); err != nil {
		return "", fmt.Errorf("unmarshal teams response: %w", err)
	}

	for _, t := range teams {
		if t.UniqueID == teamID && t.Account != "" {
			if setErr := common.CacheSet(zendutyEnrichCacheNamespace, cacheKey, []byte(t.Account)); setErr != nil {
				sc.GetLogger().Debug("zendutywebhook: failed to cache account id", "team", teamID, "error", setErr)
			}
			return t.Account, nil
		}
	}
	return "", fmt.Errorf("team %s not found in account teams", teamID)
}

// fetchZendutyAlertPayloadLabels recovers the raw upstream body for an alert and
// flattens it into labels, returning which schema it was (see
// decodeZendutyStoredPayload). Two hops: the v2 endpoint returns a presigned S3
// URL, which is then fetched without auth.
func fetchZendutyAlertPayloadLabels(sc *security.RequestContext, a zendutyAlert, tenantId, apiKey, apiBase, payloadBase string, deadline time.Time) (map[string]string, string, error) {
	if a.UniqueID == "" {
		return nil, "", errors.New("alert has no unique_id")
	}
	account, err := fetchZendutyAccountID(sc, tenantId, a.IntegrationObject.Team, apiKey, apiBase, deadline)
	if err != nil {
		return nil, "", err
	}

	url, err := zendutyAlertPayloadURL(payloadBase, a, account)
	if err != nil {
		return nil, "", err
	}

	presignBytes, err := zendutyGet(url, apiKey, "zenduty alert payload API", deadline)
	if err != nil {
		return nil, "", err
	}

	var presigned struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(presignBytes, &presigned); err != nil {
		return nil, "", fmt.Errorf("unmarshal presigned response: %w", err)
	}
	if presigned.URL == "" {
		return nil, "", errors.New("alert payload response carried no url")
	}

	// Presigned — an Authorization header would conflict with the signature.
	payloadBytes, err := zendutyGet(presigned.URL, "", zendutyPayloadObjectCall, deadline)
	if err != nil {
		return nil, "", err
	}
	return decodeZendutyStoredPayload(payloadBytes)
}

// decodeZendutyStoredPayload flattens the body Zenduty archived for an alert.
// Zenduty stores whatever the upstream integration posted: an Alertmanager
// webhook body for Prometheus-family sources, the common alert schema for Azure
// Monitor. The schema is returned so the caller can apply the right merge
// precedence; it is empty for Alertmanager.
func decodeZendutyStoredPayload(payloadBytes []byte) (map[string]string, string, error) {
	var stored struct {
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(payloadBytes, &stored); err != nil {
		return nil, "", fmt.Errorf("unmarshal alert payload: %w", err)
	}

	var probe struct {
		SchemaID string `json:"schemaId"`
	}
	// A payload that is not an object (or is absent) simply has no schemaId and
	// falls through to the Alertmanager decode, which reports it as label-less.
	_ = json.Unmarshal(stored.Payload, &probe)

	var labels map[string]string
	schema := ""
	if probe.SchemaID == azureCommonAlertSchemaID {
		var azureAlert AzureMonitorAlert
		if err := json.Unmarshal(stored.Payload, &azureAlert); err != nil {
			return nil, "", fmt.Errorf("unmarshal azure alert payload: %w", err)
		}
		labels = azureCommonSchemaToLabels(azureAlert)
		schema = azureCommonAlertSchemaID
	} else {
		var am alertmanagerPayload
		if len(stored.Payload) > 0 {
			if err := json.Unmarshal(stored.Payload, &am); err != nil {
				return nil, "", fmt.Errorf("unmarshal alert payload: %w", err)
			}
		}
		labels = alertmanagerPayloadToLabels(am)
	}

	if len(labels) == 0 {
		return nil, "", errors.New("alert payload carried no labels")
	}
	return labels, schema, nil
}

// zendutyAlertPayloadURL builds the undocumented alert-payload path. The date
// segments come from the alert's own creation_date in UTC and are NOT
// zero-padded — "2026/7/29", not "2026/07/29". A padded path 404s.
func zendutyAlertPayloadURL(payloadBase string, a zendutyAlert, account string) (string, error) {
	created, err := time.Parse(time.RFC3339, a.CreationDate)
	if err != nil {
		return "", fmt.Errorf("parse alert creation_date %q: %w", a.CreationDate, err)
	}
	created = created.UTC()

	if account == "" || a.IntegrationObject.Team == "" ||
		a.IntegrationObject.Service == "" || a.IntegrationObject.UniqueID == "" {
		return "", errors.New("alert is missing account/team/service/integration ids")
	}

	return fmt.Sprintf("%s/incidents/get_alert_payload/alert_payload/%s/%s/%s/%s/%d/%d/%d/%s.json/",
		payloadBase, account, a.IntegrationObject.Team, a.IntegrationObject.Service,
		a.IntegrationObject.UniqueID, created.Year(), int(created.Month()), created.Day(), a.UniqueID), nil
}

// alertmanagerPayload is the Alertmanager v4 webhook body Zenduty archives.
type alertmanagerPayload struct {
	Alerts []struct {
		Labels       map[string]string `json:"labels"`
		Annotations  map[string]string `json:"annotations"`
		GeneratorURL string            `json:"generatorURL"`
		Fingerprint  string            `json:"fingerprint"`
	} `json:"alerts"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
}

// alertmanagerPayloadToLabels flattens an Alertmanager body into the SAME key
// vocabulary parseFiringLabels produces for PagerDuty, so both sources feed
// resolveSubjectFromLabels identically and nothing downstream needs to care
// which integration an alert arrived through.
//
// Annotations are flattened unprefixed, matching parseFiringLabels exactly.
// That means an annotation and a label of the same name collide — a known wart
// on the PagerDuty path, deliberately mirrored here rather than fixed on one
// side only. Fixing it belongs in a change that moves both.
func alertmanagerPayloadToLabels(p alertmanagerPayload) map[string]string {
	labels := map[string]string{}

	// commonLabels covers the whole group; fall back to the first alert's own
	// labels when Alertmanager grouped nothing in common.
	src := p.CommonLabels
	if len(src) == 0 && len(p.Alerts) > 0 {
		src = p.Alerts[0].Labels
	}
	for k, v := range src {
		if v != "" {
			labels[k] = v
		}
	}

	ann := p.CommonAnnotations
	if len(ann) == 0 && len(p.Alerts) > 0 {
		ann = p.Alerts[0].Annotations
	}
	for k, v := range ann {
		if v != "" {
			labels[k] = v
		}
	}

	if len(p.Alerts) > 0 {
		first := p.Alerts[0]
		// PagerDuty derives source_url from the "Source:" line of the rendered
		// firing text; generatorURL is the same thing pre-rendering.
		if first.GeneratorURL != "" {
			labels["source_url"] = first.GeneratorURL
		}
		// Alertmanager's own fingerprint — a per-series dedup key hashed from the
		// alert's labels. A short-lived label value (a RabbitMQ channel pid, a
		// rescheduled pod) changes it on every firing, so normalize those first.
		if first.Fingerprint != "" {
			labels["nb_alert_fingerprint"] = core.StableAlertmanagerFingerprint("zenduty", first.Fingerprint, first.Labels)
		}
		labels["nb_alert_firing_count"] = strconv.Itoa(len(p.Alerts))
	}

	return labels
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
