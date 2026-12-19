package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The alert-playbook trial record sits beside the change plan without changing how the plan reads back.
func TestMarshalInvestigationAnalysis(t *testing.T) {
	plan := &codeChangePlan{Kind: "deployment", Files: []string{"values.yaml"}, Change: "raise limit", TargetValue: "512Mi"}
	record := &alertPlaybookRecord{Arm: playbookArmInject, Key: "k", Workload: "ns/a", DocVersion: 3, Injected: true}

	assert.Equal(t, "", marshalInvestigationAnalysis(nil, nil), "neither keeps the column empty")
	assert.Equal(t, marshalCodeChangePlan(plan), marshalInvestigationAnalysis(plan, nil), "a plan alone is stored as before")

	raw := marshalInvestigationAnalysis(nil, record)
	assert.Nil(t, unmarshalCodeChangePlan(raw), "a trial record alone is not mistaken for a plan")
	var doc struct {
		AlertPlaybook *alertPlaybookRecord `json:"alert_playbook"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &doc))
	require.NotNil(t, doc.AlertPlaybook)
	assert.Equal(t, *record, *doc.AlertPlaybook)

	got := unmarshalCodeChangePlan(marshalInvestigationAnalysis(plan, record))
	require.NotNil(t, got)
	assert.Equal(t, *plan, *got, "the plan stays readable beside the record")
}
