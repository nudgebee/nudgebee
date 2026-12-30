package api

import (
	"testing"

	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The planner's cause_class and fix_kind come from fixed lists; any other value is "other", none stays empty.
func TestNormalizePlanClassifiesActions(t *testing.T) {
	yes := true
	plan := RemediationPlan{Actions: []RemediationAction{
		{Action: "Raise memory", Kind: "fix", Confidence: 80, CauseClass: " OOM ", FixKind: "raise_memory_limit", Risky: &yes,
			ExecuteCommand: "kubectl set resources deployment/api -n demo --limits=memory=1Gi"},
		{Action: "Restart", Kind: "mitigation", Confidence: 40, CauseClass: "memory leak", FixKind: "",
			ExecuteCommand: "kubectl rollout restart deployment/api -n demo"},
	}}
	normalizePlan(&plan, nil, nil)
	require.Len(t, plan.Actions, 2)
	assert.Equal(t, "oom", plan.Actions[0].CauseClass)
	assert.Equal(t, "raise_memory_limit", plan.Actions[0].FixKind)
	assert.Equal(t, "other", plan.Actions[1].CauseClass)
	assert.Empty(t, plan.Actions[1].FixKind, "left out stays left out")
}

// A decision freezes the step's facts as the person saw them; a missing risky is written as true.
func TestWithPlanStepFacts(t *testing.T) {
	no := false
	plan := RemediationPlan{Actions: []RemediationAction{
		{Action: "Grant role", Kind: "fix", Confidence: 70, CauseClass: "permission", FixKind: "rbac_change"},
		{Action: "Restart", Kind: "mitigation", Confidence: 30, CauseClass: "oom", FixKind: "restart", Risky: &no, RiskyReason: " "},
	}}
	data := map[string]any{}
	withPlanStepFacts(data, plan, "0:apply")
	assert.Equal(t, map[string]any{"shown_confidence": 70, "action": "Grant role", "kind": "fix", "risky": true,
		"cause_class": "permission", "fix_kind": "rbac_change"}, data["plan_facts"])

	data = map[string]any{}
	withPlanStepFacts(data, plan, "1:rollback")
	assert.Equal(t, false, data["plan_facts"].(map[string]any)["risky"])
	assert.NotContains(t, data["plan_facts"], "risky_reason")

	data = map[string]any{}
	withPlanStepFacts(data, plan, "2:apply")
	assert.NotContains(t, data, "plan_facts", "a step the plan does not have")
}

// record_verdict checks its arguments before it looks for the follow-up, and outside a follow-up it refuses.
func TestRecordVerdictRefusals(t *testing.T) {
	_, err := recordVerdict(toolcore.NbToolContext{}, "worked", "x")
	assert.ErrorContains(t, err, "verdict must be fixed, not_fixed or unclear")
	_, err = recordVerdict(toolcore.NbToolContext{}, "fixed", "")
	assert.ErrorContains(t, err, "pass the reason")
	_, err = recordVerdict(toolcore.NbToolContext{}, "fixed", "alert closed")
	assert.ErrorContains(t, err, "only a follow-up check of a remediation run can use this")
}
