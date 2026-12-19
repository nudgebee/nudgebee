package triage

import (
	"context"
	"testing"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/llm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The decision is written onto the alert's labels once, merged with what is there.
func TestDecidePolicy_WritesTheDecisionOntoTheLabelsOnce_DB(t *testing.T) {
	db := muteTestDB(t)
	_, err := db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, labels jsonb, fingerprint text, cloud_account_id uuid, starts_at timestamp)`)
	require.NoError(t, err)
	ev := eventWithLabels(t, `{"client":"example-client"}`)
	_, err = db.Exec(`INSERT INTO events VALUES ($1, '{"client":"example-client"}')`, ev.Id)
	require.NoError(t, err)

	calls := stubPolicy(t, true, llm.TriagePolicyResult{Status: "ok", Applies: true, Level: "P0", QuotedLine: dbLine,
		KBRef: &llm.TriagePolicyKBRef{ID: "kb-1", Name: "NOC severity policy"}, PolicyVersion: "v1"}, nil)
	d := decidePolicy(context.Background(), db, ev, true)
	require.NotNil(t, d)
	assert.True(t, d.Applies())
	assert.Equal(t, 1, *calls)

	var labels string
	require.NoError(t, db.Get(&labels, `SELECT labels::text FROM events WHERE id = $1`, ev.Id))
	assert.JSONEq(t, `{"client":"example-client","nb_policy_status":"ok","nb_policy_level":"P0","nb_policy_line":"`+dbLine+`",
		"nb_policy_kb":"NOC severity policy","nb_policy_version":"v1","nb_policy_facts":"`+policyFactsKey(policyFactsFor(ev))+`"}`, labels)
	assert.Equal(t, "P0", jsonObject(ev.Labels)["nb_policy_level"], "the in-memory alert matches the row")

	// A redelivered message that asks again does not overwrite the first decision.
	policyCheckFn = func(string, string, llm.TriagePolicyAlertFacts) (llm.TriagePolicyResult, error) {
		return llm.TriagePolicyResult{Status: "ok", Applies: false, PolicyVersion: "v1"}, nil
	}
	decidePolicy(context.Background(), db, eventWithLabels(t, `{}`), true)
	require.NoError(t, db.Get(&labels, `SELECT labels->>'nb_policy_level' FROM events WHERE id = $1`, ev.Id))
	assert.Equal(t, "P0", labels)
}

func TestDecidePolicy_UnreachableIsFailed_DB(t *testing.T) {
	db := muteTestDB(t)
	_, err := db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, labels jsonb, fingerprint text, cloud_account_id uuid, starts_at timestamp)`)
	require.NoError(t, err)
	ev := eventWithLabels(t, `{}`)
	_, err = db.Exec(`INSERT INTO events VALUES ($1, NULL)`, ev.Id)
	require.NoError(t, err)

	stubPolicy(t, true, llm.TriagePolicyResult{}, llm.ErrTriagePolicyUnreachable)
	d := decidePolicy(context.Background(), db, ev, true)
	require.NotNil(t, d)
	assert.Equal(t, policyStatusFailed, d.Status)
	assert.False(t, d.Applies())
	var status string
	require.NoError(t, db.Get(&status, `SELECT labels->>'nb_policy_status' FROM events WHERE id = $1`, ev.Id))
	assert.Equal(t, policyStatusFailed, status)
}

// A timeout pauses the account whose check it was, and its next alerts say why
// they were not checked; another account is still checked.
func TestDecidePolicy_TimeoutPausesOnlyThatAccount_DB(t *testing.T) {
	db := muteTestDB(t)
	_, err := db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, labels jsonb, fingerprint text, cloud_account_id uuid, starts_at timestamp)`)
	require.NoError(t, err)

	calls := stubPolicy(t, true, llm.TriagePolicyResult{}, llm.ErrTriagePolicyTimeout)
	first := eventWithLabels(t, `{}`)
	second := eventWithLabels(t, `{}`)
	second.Id = "11111111-0000-4000-8000-000000000002"
	other := eventWithLabels(t, `{}`)
	other.Id = "11111111-0000-4000-8000-000000000003"
	otherAccount := "33333333-0000-4000-8000-000000000004"
	other.CloudAccountId = &otherAccount
	for _, ev := range []string{first.Id, second.Id, other.Id} {
		_, err = db.Exec(`INSERT INTO events VALUES ($1, NULL)`, ev)
		require.NoError(t, err)
	}

	reason := func(id string) string {
		var r string
		require.NoError(t, db.Get(&r, `SELECT labels->>'nb_policy_reason' FROM events WHERE id = $1`, id))
		return r
	}
	d := decidePolicy(context.Background(), db, first, true)
	require.NotNil(t, d)
	assert.Equal(t, policyReasonTimeout, reason(first.Id))
	assert.Equal(t, 1, *calls)

	decidePolicy(context.Background(), db, second, true)
	assert.Equal(t, policyReasonPaused, reason(second.Id))
	assert.Equal(t, 1, *calls, "the paused account is not asked")

	decidePolicy(context.Background(), db, other, true)
	assert.Equal(t, 2, *calls, "another account is still checked")
}

// A later firing of the same alert, on the same facts and policy version, reuses
// the earlier decision without asking; other facts or a new version ask again.
func TestDecidePolicy_ReusesAnEarlierFiringsDecision_DB(t *testing.T) {
	db := muteTestDB(t)
	_, err := db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, labels jsonb, fingerprint text, cloud_account_id uuid, starts_at timestamp)`)
	require.NoError(t, err)
	fp := "fp-db-02"
	mk := func(id, labels string) *models.Event {
		ev := eventWithLabels(t, labels)
		ev.Id, ev.Fingerprint = id, &fp
		_, err := db.Exec(`INSERT INTO events VALUES ($1, $2::jsonb, $3, $4, now())`, id, labels, fp, *ev.CloudAccountId)
		require.NoError(t, err)
		return ev
	}
	calls := stubPolicy(t, true, llm.TriagePolicyResult{Status: "ok", Applies: true, Level: "P0", QuotedLine: dbLine,
		KBRef: &llm.TriagePolicyKBRef{ID: "kb-1", Name: "NOC"}, PolicyVersion: "v1"}, nil)

	first := mk("11111111-0000-4000-8000-0000000000a1", `{}`)
	require.True(t, decidePolicy(context.Background(), db, first, true).Applies())
	assert.Equal(t, 1, *calls)

	second := mk("11111111-0000-4000-8000-0000000000a2", `{}`)
	d := decidePolicy(context.Background(), db, second, true)
	require.True(t, d.Applies())
	assert.Equal(t, "P0", d.Level)
	assert.Equal(t, first.Id, d.From)
	assert.Equal(t, 1, *calls, "the second firing is not asked again")
	var from string
	require.NoError(t, db.Get(&from, `SELECT labels->>'nb_policy_from' FROM events WHERE id = $1`, second.Id))
	assert.Equal(t, first.Id, from)

	other := mk("11111111-0000-4000-8000-0000000000a3", `{"client":"another-client"}`)
	decidePolicy(context.Background(), db, other, true)
	assert.Equal(t, 2, *calls, "different facts are asked")

	policyStateFn = func(string, string) (llm.TriagePolicyState, error) {
		return llm.TriagePolicyState{HasPolicy: true, PolicyVersion: "v2"}, nil
	}
	resetPolicyCache()
	edited := mk("11111111-0000-4000-8000-0000000000a4", `{}`)
	decidePolicy(context.Background(), db, edited, true)
	assert.Equal(t, 3, *calls, "a changed policy is asked")
}

// A decision older than the reuse window is not reused, so a chronic alert never
// scans its whole history.
func TestDecidePolicy_DoesNotReuseAnOldDecision_DB(t *testing.T) {
	db := muteTestDB(t)
	_, err := db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, labels jsonb, fingerprint text, cloud_account_id uuid, starts_at timestamp)`)
	require.NoError(t, err)
	fp := "fp-old"
	calls := stubPolicy(t, true, llm.TriagePolicyResult{Status: "ok", Applies: true, Level: "P0", QuotedLine: dbLine, PolicyVersion: "v1"}, nil)

	old := eventWithLabels(t, `{}`)
	old.Id, old.Fingerprint = "11111111-0000-4000-8000-0000000000b1", &fp
	key := policyFactsKey(policyFactsFor(old))
	_, err = db.Exec(`INSERT INTO events VALUES ($1, $2::jsonb, $3, $4, now() - interval '40 days')`, old.Id,
		`{"nb_policy_status":"ok","nb_policy_level":"P0","nb_policy_version":"v1","nb_policy_facts":"`+key+`"}`, fp, *old.CloudAccountId)
	require.NoError(t, err)

	fresh := eventWithLabels(t, `{}`)
	fresh.Id, fresh.Fingerprint = "11111111-0000-4000-8000-0000000000b2", &fp
	_, err = db.Exec(`INSERT INTO events VALUES ($1, '{}'::jsonb, $2, $3, now())`, fresh.Id, fp, *fresh.CloudAccountId)
	require.NoError(t, err)

	d := decidePolicy(context.Background(), db, fresh, true)
	require.NotNil(t, d)
	assert.Empty(t, d.From, "a 40-day-old decision is not reused")
	assert.Equal(t, 1, *calls)
}
