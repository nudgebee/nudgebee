package triage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/llm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dbLine = "A database server (hostname starting with db-) that is down or unreachable is Critical."

func verdictResult(score int) *ScoreResult {
	return &ScoreResult{Score: score, Priority: scoreToPriority(score), Factors: map[string]interface{}{
		"scoring_path": "llm_verdict", "band": "P3..P1",
	}}
}

func TestApplyPolicyDecision_SetsTheBandAndTheLine(t *testing.T) {
	r := verdictResult(47) // P2 by the class verdict
	applyPolicyDecision(r, &PolicyDecision{Status: policyStatusOK, Level: "P0", Line: dbLine, KB: "NOC severity policy"})
	assert.Equal(t, "P0", r.Priority)
	assert.GreaterOrEqual(t, r.Score, 80)
	assert.Equal(t, "P0..P0", r.Factors["band"])
	assert.Equal(t, authorityKBPolicy, r.Factors["authority"])
	assert.Equal(t, dbLine, r.Factors["policy_line"])
	assert.Equal(t, "NOC severity policy", r.Factors["policy_kb"])
	assert.Equal(t, 80, clampToBand(r.Score-30, r.Factors), "an additive rule stays inside the policy band")

	low := verdictResult(70)
	applyPolicyDecision(low, &PolicyDecision{Status: policyStatusOK, Level: "P3", Line: "x"})
	assert.Equal(t, "P3", low.Priority, "the policy can lower a level too")
}

func TestApplyPolicyDecision_Precedence(t *testing.T) {
	human := absoluteHumanResult("P2", authorityHumanEvent, "")
	applyPolicyDecision(human, &PolicyDecision{Status: policyStatusOK, Level: "P0", Line: dbLine})
	assert.Equal(t, "P2", human.Priority, "a per-event human correction outranks the policy")
	assert.Equal(t, "P0", human.Factors["policy_level"], "the breakdown still shows what the policy said")

	pin := absoluteHumanResult("P3", authorityHumanClass, "rule-1")
	applyPolicyDecision(pin, &PolicyDecision{Status: policyStatusOK, Level: "P0", Line: dbLine})
	assert.Equal(t, "P0", pin.Priority, "the policy names the device, a class pin only the class")
	assert.Equal(t, authorityKBPolicy, pin.Factors["authority"])
}

func TestApplyPolicyDecision_NonDecisionsOnlyRecord(t *testing.T) {
	for _, d := range []*PolicyDecision{{Status: policyStatusOK}, {Status: policyStatusFailed}} {
		r := verdictResult(47)
		applyPolicyDecision(r, d)
		assert.Equal(t, 47, r.Score)
		assert.Equal(t, "P3..P1", r.Factors["band"])
		assert.Equal(t, d.Status, r.Factors["policy_status"])
		assert.Equal(t, false, r.Factors["policy_applies"])
	}
	r := verdictResult(47)
	applyPolicyDecision(r, nil)
	assert.NotContains(t, r.Factors, "policy_status", "no policy, nothing recorded")
}

func eventWithLabels(t *testing.T, raw string) *models.Event {
	t.Helper()
	labels := models.Json{}
	require.NoError(t, json.Unmarshal([]byte(raw), &labels))
	tenant, account, subject := "5c0a2b6e-0d7b-4e57-9d0a-3c4f7a1f9b10", "33333333-0000-4000-8000-000000000003", "db-02"
	return &models.Event{Id: "11111111-0000-4000-8000-000000000001", Title: "Host unreachable on db-02",
		Tenant: &tenant, CloudAccountId: &account, SubjectName: &subject, Labels: &labels}
}

func TestPolicyFactsFor_ReadsTheAlertLabels(t *testing.T) {
	f := policyFactsFor(eventWithLabels(t, `{"client":"example-client","group":"HQ","source_tool":"SolarWinds Observability","checks":"Host unreachable","severity_raw":"critical","email_kind":"alert"}`))
	assert.Equal(t, llm.TriagePolicyAlertFacts{
		Title: "Host unreachable on db-02", SubjectName: "db-02", Client: "example-client", Group: "HQ",
		SourceTool: "SolarWinds Observability", Check: "Host unreachable", State: "alert", Severity: "critical",
	}, f)
}

func TestDecidePolicy_ReadsAnExistingDecisionWithoutAsking(t *testing.T) {
	calls := stubPolicy(t, true, llm.TriagePolicyResult{}, nil)
	ev := eventWithLabels(t, `{"nb_policy_status":"ok","nb_policy_level":"P0","nb_policy_line":"`+dbLine+`","nb_policy_kb":"NOC"}`)
	for _, ask := range []bool{true, false} {
		d := decidePolicy(context.Background(), nil, ev, ask)
		require.NotNil(t, d)
		assert.True(t, d.Applies())
		assert.Equal(t, "P0", d.Level)
	}
	assert.Zero(t, *calls, "a decided alert is never asked again")

	assert.Nil(t, decidePolicy(context.Background(), nil, eventWithLabels(t, `{}`), false), "re-score paths only read")
	assert.Zero(t, *calls)
}

func stubPolicy(t *testing.T, has bool, result llm.TriagePolicyResult, checkErr error) *int {
	t.Helper()
	calls := 0
	prevState, prevCheck := policyStateFn, policyCheckFn
	policyStateFn = func(string, string) (llm.TriagePolicyState, error) {
		return llm.TriagePolicyState{HasPolicy: has, PolicyVersion: "v1"}, nil
	}
	policyCheckFn = func(string, string, llm.TriagePolicyAlertFacts) (llm.TriagePolicyResult, error) {
		calls++
		return result, checkErr
	}
	resetPolicyCache()
	t.Cleanup(func() { policyStateFn, policyCheckFn = prevState, prevCheck; resetPolicyCache() })
	return &calls
}

func resetPolicyCache() {
	policyMu.Lock()
	policyHasPolicy, policyNoPolicy, policyPausedUntil = map[string]policyCacheEntry{}, map[string]time.Time{}, time.Time{}
	policyAccountPause = map[string]time.Time{}
	policyMu.Unlock()
}

func TestAccountPolicyVersion_CachesAndPausesOnFailure(t *testing.T) {
	calls := 0
	prev := policyStateFn
	t.Cleanup(func() { policyStateFn = prev; resetPolicyCache() })
	resetPolicyCache()
	fail := false
	policyStateFn = func(string, string) (llm.TriagePolicyState, error) {
		calls++
		if fail {
			return llm.TriagePolicyState{}, llm.ErrTriagePolicyUnreachable
		}
		return llm.TriagePolicyState{HasPolicy: true, PolicyVersion: "v1"}, nil
	}
	ctx := context.Background()
	assert.Equal(t, "v1", accountPolicyVersion(ctx, "t", "a"))
	assert.Equal(t, "v1", accountPolicyVersion(ctx, "t", "a"))
	assert.Equal(t, 1, calls, "cached")

	fail = true
	assert.Empty(t, accountPolicyVersion(ctx, "t", "other"), "unknown and unreachable: treated as no policy")
	calls = 0
	assert.Empty(t, accountPolicyVersion(ctx, "t", "third"))
	assert.Zero(t, calls, "after a failure, llm-server is not asked for a while")
}

func TestDecidePolicy_NoPolicyAsksNothing(t *testing.T) {
	calls := stubPolicy(t, false, llm.TriagePolicyResult{}, errors.New("unused"))
	assert.Nil(t, decidePolicy(context.Background(), nil, eventWithLabels(t, `{}`), true))
	assert.Zero(t, *calls)
}

func TestAccountPolicyVersion_OnlyAnUnreachableServerPausesEveryone(t *testing.T) {
	prev := policyStateFn
	t.Cleanup(func() { policyStateFn = prev; resetPolicyCache() })
	resetPolicyCache()
	calls := 0
	policyStateFn = func(string, string) (llm.TriagePolicyState, error) {
		calls++
		return llm.TriagePolicyState{}, llm.ErrTriagePolicyRefused
	}
	ctx := context.Background()
	assert.Empty(t, accountPolicyVersion(ctx, "t", "a"))
	assert.Empty(t, accountPolicyVersion(ctx, "t", "b"))
	assert.Equal(t, 2, calls, "one account's refused request does not pause the others")
}

// Only what the failure says is broken is paused: llm-server (every account) when
// it cannot be reached, one account when its model is slow, nothing when the
// budget gate answered.
func TestRecordCheckFailure_PausesOnlyWhatBroke(t *testing.T) {
	t.Cleanup(resetPolicyCache)
	now := time.Now()
	cases := []struct {
		err           error
		reason        string
		globalPause   bool
		accountPaused bool
	}{
		{llm.ErrTriagePolicyBudgetExceeded, policyReasonBudget, false, false},
		{llm.ErrTriagePolicyRefused, policyReasonRefused, false, false},
		{llm.ErrTriagePolicyNoReply, policyReasonNoReply, false, false},
		{errors.New("encoding"), policyReasonCheckFailure, false, false},
		{llm.ErrTriagePolicyTimeout, policyReasonTimeout, false, true},
		{llm.ErrTriagePolicyUnreachable, policyReasonUnreachable, true, false},
	}
	for _, tc := range cases {
		resetPolicyCache()
		assert.Equal(t, tc.reason, recordCheckFailure("a", tc.err, now), tc.reason)
		policyMu.Lock()
		global := now.Before(policyPausedUntil)
		policyMu.Unlock()
		assert.Equal(t, tc.globalPause, global, tc.reason)
		assert.Equal(t, tc.accountPaused, accountPaused("a", now), tc.reason)
		assert.False(t, accountPaused("b", now), "another account is never paused: %s", tc.reason)
	}
	assert.False(t, accountPaused("a", now.Add(policyPauseAfterFailure+time.Second)), "a pause ends")
}

func TestApplyPolicyDecision_KeepsWhyACheckFailed(t *testing.T) {
	r := verdictResult(47)
	applyPolicyDecision(r, &PolicyDecision{Status: policyStatusFailed, Reason: policyReasonBudget})
	assert.Equal(t, policyReasonBudget, r.Factors["policy_reason"])
	assert.Equal(t, 47, r.Score, "today's level stays")
}

func TestPolicyFactsKey_IgnoresTheDescription(t *testing.T) {
	a := llm.TriagePolicyAlertFacts{Title: "Host unreachable on db-02", SubjectName: "db-02", Check: "Host unreachable", Description: "at 10:01"}
	b := a
	b.Description = "at 10:07"
	assert.Equal(t, policyFactsKey(a), policyFactsKey(b), "a description that changes per firing keeps the key")
	c := a
	c.SubjectName = "db-03"
	assert.NotEqual(t, policyFactsKey(a), policyFactsKey(c))
}
