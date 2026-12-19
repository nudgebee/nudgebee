package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveEventQuery_MatchesFindingIdAndFingerprint pins the fix for PagerDuty
// resolves never closing anything. resolveEvent looks the event up by the id the
// resolve delivery carries (the PagerDuty incident id), but the PagerDuty parser
// overwrites Investigation.Fingerprint with the CEF dedup_key — stable across every
// incident for the same alert — so events.fingerprint never equals that id and the
// UPDATE matched zero rows. finding_id does equal it, because
// convertWebhookEventToEvent writes FindingId from EventId.
func TestResolveEventQuery_MatchesFindingIdAndFingerprint(t *testing.T) {
	q := strings.ToLower(ResolveEventQuery)

	assert.Contains(t, q, "fingerprint = $3", "fingerprint must still match — sources that key on it depend on this")
	assert.Contains(t, q, "finding_id = $3", "finding_id must match too, or PagerDuty resolves close nothing")
	assert.Contains(t, q, "or", "the two id predicates must be an OR, not an AND")

	// Both predicates share $3, so the caller passes one id and either column may
	// satisfy it. A second id placeholder would mean the ids had drifted apart.
	// ($5 is the resolve's end time; the WHERE clause uses it only for the
	// starts_at guard, which TestFingerprintCloseQueries_OnlyCloseFiringsThatStartedBeforeTheResolve pins.)
	assert.Contains(t, q, "(finding_id = $3 or (fingerprint = $3 and", "the two id predicates must share a single parameter")
	assert.NotRegexp(t, `(fingerprint|finding_id) = \$[^3]`, q, "the two id predicates must share a single parameter")
}

// A resolve must stamp ends_at in the same statement that sets status. Consumers
// that measure how long an alert ran — triage.computeAlertQuality most visibly —
// count only rows where ends_at IS NOT NULL AND ends_at > starts_at, so a CLOSED
// row left open-ended reads as "never resolved", drives the rule's
// resolution_rate to 0, and gets a healthy alert classified "broken".
func TestResolveEventQuery_StampsEndsAt(t *testing.T) {
	q := strings.ToLower(ResolveEventQuery)

	assert.Contains(t, q, "ends_at = coalesce(ends_at, $5)",
		"must stamp ends_at, preserving any end time the ingest path already recorded")
	assert.Contains(t, q, "set status = $4, ends_at =",
		"status and ends_at must be set together, so a close can never land without an end time")
}

// The lookup must stay scoped to one tenant and one cloud account: fingerprints
// and finding ids are only unique within an account, and tenant is the leading
// column of events_cloudaccount_findingid, so dropping it costs the finding_id
// predicate its index.
func TestResolveEventQuery_IsTenantAndAccountScoped(t *testing.T) {
	q := strings.ToLower(ResolveEventQuery)

	assert.Contains(t, q, "tenant = $1")
	assert.Contains(t, q, "cloud_account_id = $2")
}

// Closing an already-closed event must stay a no-op: resolveEvent publishes a
// resolved notification for every id the UPDATE returns, so without the guard a
// repeated resolve delivery would re-notify.
func TestResolveEventQuery_OnlyTransitionsOpenEvents(t *testing.T) {
	q := strings.ToLower(ResolveEventQuery)

	assert.Contains(t, q, "status != $4")
	assert.Contains(t, q, "returning id")
}

// The trigger_investigation close statements (issue #39585) keep the same close
// semantics as the webhook one: ends_at stamped with status, already-CLOSED rows
// untouched so a repeated resolve returns nothing and notifies nobody.
func TestTriggerInvestigationCloseQueries_ShareCloseSemantics(t *testing.T) {
	for name, q := range map[string]string{
		"by id":          strings.ToLower(CloseEventByIdQuery),
		"by fingerprint": strings.ToLower(CloseEventsByFingerprintQuery),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Regexp(t, `set status = \$\d, ends_at = coalesce\(ends_at, \$\d\)`, q)
			assert.Regexp(t, `status != \$\d`, q)
			assert.Contains(t, q, "returning id")
		})
	}
}

// finding_id and fingerprint are both chosen by the sender, so a resolve may only
// close its own source's events — an automation's RESOLVED must never close an
// Alertmanager or Zenduty event that happens to share the id.
func TestTriggerInvestigationCloseQueries_AreSourceScoped(t *testing.T) {
	assert.Contains(t, strings.ToLower(CloseEventByIdQuery), "source = $4")
	assert.Contains(t, strings.ToLower(CloseEventsByFingerprintQuery), "source = $6")
}

// Closing by fingerprint must stay inside one tenant and account, like the webhook
// resolve: fingerprints are only unique within an account.
func TestCloseEventsByFingerprintQuery_IsTenantAndAccountScoped(t *testing.T) {
	q := strings.ToLower(CloseEventsByFingerprintQuery)

	assert.Contains(t, q, "tenant = $1")
	assert.Contains(t, q, "cloud_account_id = $2")
	assert.Contains(t, q, "fingerprint = $3")
	assert.NotContains(t, q, "finding_id", "a fingerprint close must not also match by finding_id")
}

// A fingerprint names every firing of an alert, so a resolve delivered late (a
// retry, a slow queue) closed the firing that came after it — firing#1,
// resolved#1, firing#2, then resolved#1 again closed firing#2 with an end time
// before its own start. Both fingerprint closes must only touch firings that
// started at or before the end time they stamp, and the guard must compare
// against that same parameter so a resolve with no reported end (stamped with
// the delivery time) still closes everything that started before it arrived.
// Rows with no starts_at stay closable.
func TestFingerprintCloseQueries_OnlyCloseFiringsThatStartedBeforeTheResolve(t *testing.T) {
	for name, query := range map[string]string{
		"webhook resolve":               ResolveEventQuery,
		"trigger_investigation resolve": CloseEventsByFingerprintQuery,
	} {
		t.Run(name, func(t *testing.T) {
			q := strings.ToLower(query)
			assert.Contains(t, q, "ends_at = coalesce(ends_at, $5)")
			_, where, found := strings.Cut(q, " where ")
			require.True(t, found, "query must have a WHERE clause")
			assert.Contains(t, where, "(starts_at is null or starts_at <= $5)",
				"a resolve must not close a firing that started after it ended")
		})
	}
}

// A webhook resolve that matches by finding_id names the one firing it ends, as
// CloseEventByIdQuery does, so the starts_at guard applies to the fingerprint
// match only. Guarding the id match too would leave that firing open whenever
// its sender's clock runs ahead of the resolve's end.
func TestResolveEventQuery_GuardsOnlyTheFingerprintMatch(t *testing.T) {
	q := strings.ToLower(ResolveEventQuery)
	assert.Contains(t, q, "(finding_id = $3 or (fingerprint = $3 and (starts_at is null or starts_at <= $5)))")
}
