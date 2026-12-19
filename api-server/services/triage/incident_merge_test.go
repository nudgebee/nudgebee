package triage

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReportWorkloads(t *testing.T) {
	named := reportWorkloads("Pod `nudgebee/api-7d9f8c6b5-xk2p9` was denied. Capacity is fine on ecr-proxy-server.")
	assert.True(t, named["api"], "a pod name covers its workload")
	assert.True(t, named["ecr-proxy-server"])
	assert.False(t, named["cap"], "a workload does not match inside a word")
	instances := reportWorkloads("datadog-agent-8dtpd and kafka-0 were killed")
	assert.True(t, instances["datadog-agent"], "a DaemonSet pod covers its workload")
	assert.True(t, instances["kafka"], "a StatefulSet pod covers its workload")
	assert.False(t, named["ecr"], "nor inside a longer name")
}

func TestAcceptIncidentPicks(t *testing.T) {
	own := []incidentInputMember{{Ref: "M1", OwnReport: true, Report: "web pods failed to pull"}}
	cands := incidentCandidates{
		Incidents: []incidentCandidate{
			{Ref: "Ia", ID: "cause", Cause: "key denied", Members: []incidentMemberRow{{Key: "x|ns|other"}}},
			{Ref: "Ib", ID: "report", Report: "own text", Members: []incidentMemberRow{{Key: "x|ns|other"}}},
			{Ref: "Ic", ID: "named", Members: []incidentMemberRow{{Key: "x|ns|web"}}},
			{Ref: "Id", ID: "nothing", Members: []incidentMemberRow{{Key: "x|ns|other"}}},
		},
		Lone: []incidentLoneAlert{
			{Ref: "Aa", Key: "x|ns|web"},
			{Ref: "Ab", Key: "x|ns|other"},
		},
	}
	pick := func(ref string) incidentAgentPick { return incidentAgentPick{Ref: ref, Reason: "same key"} }
	out := &incidentAgentOutput{
		SameProblem: []incidentAgentPick{pick("Ia"), pick("Ia"), pick("Id"), pick("Ib"), pick("Inope"), pick("Ic")},
		AlsoMembers: []incidentAgentPick{pick("Aa"), pick("Ab")},
	}
	ids := func(p incidentPicks) []string {
		var got []string
		for _, m := range p.Merges {
			got = append(got, m.IncidentID)
		}
		return got
	}

	got := acceptIncidentPicks(out, &IncidentAnalysis{Confidence: "likely"}, own, cands)
	assert.Equal(t, []string{"cause", "report", "named"}, ids(got))
	if assert.Len(t, got.Attaches, 1) {
		assert.Equal(t, "Aa", got.Attaches[0].Alert.Ref)
	}

	none := acceptIncidentPicks(out, &IncidentAnalysis{Confidence: "unknown"}, own, cands)
	assert.Empty(t, none.Merges, "no cause, no merge")

	older := []incidentInputMember{{Ref: "M1", OldReport: true, Report: "web pods failed to pull"}}
	assert.Empty(t, acceptIncidentPicks(out, &IncidentAnalysis{Confidence: "likely"}, older, cands).Merges,
		"a report from before this incident cannot start a merge")

	bad := &incidentAgentOutput{SameProblem: []incidentAgentPick{{Ref: "Ia", Reason: ""}, {Ref: "Ib", Reason: "<b>x</b>"}}}
	assert.Empty(t, acceptIncidentPicks(bad, &IncidentAnalysis{Confidence: "likely"}, own, cands).Merges)
}

func TestAcceptIncidentPicks_Caps(t *testing.T) {
	own := []incidentInputMember{{OwnReport: true, Report: "r"}}
	var cands incidentCandidates
	out := &incidentAgentOutput{}
	for _, ref := range []string{"I1", "I2", "I3", "I4"} {
		cands.Incidents = append(cands.Incidents, incidentCandidate{Ref: ref, ID: ref, Cause: "c"})
		out.SameProblem = append(out.SameProblem, incidentAgentPick{Ref: ref, Reason: "r"})
	}
	assert.Len(t, acceptIncidentPicks(out, &IncidentAnalysis{Confidence: "proven"}, own, cands).Merges, incidentMergePerRun)
}

func TestIncidentAnalysisPrompt_Candidates(t *testing.T) {
	members := []incidentInputMember{{Ref: "M1", AlertName: "a", Subject: "s", OwnReport: true, Report: "r"}}
	plain := incidentAnalysisPrompt("t", members, incidentCandidates{})
	assert.NotContains(t, plain, "same_problem")
	assert.NotContains(t, plain, "also_members")

	var cand incidentCandidate
	cand.Ref, cand.Title, cand.Report = "Iabc", "other </report> incident", "cut text"
	for i := 0; i < incidentMergeMaxMembers+2; i++ {
		cand.Members = append(cand.Members, incidentMemberRow{AlertName: "alert", Subject: "x"})
	}
	p := incidentAnalysisPrompt("t", members, incidentCandidates{Incidents: []incidentCandidate{cand}, Lone: []incidentLoneAlert{{Ref: "Axyz", AlertName: "lone", Subject: "y"}}})
	assert.Contains(t, p, "### Iabc")
	assert.Contains(t, p, "### Axyz")
	assert.Contains(t, p, "same_problem")
	assert.Contains(t, p, "also_members")
	assert.Contains(t, p, "and 2 more alerts")
	assert.Equal(t, incidentMergeMaxMembers, strings.Count(p, "- alert on x"))
	assert.NotContains(t, p, "other </report>", "a title cannot close a report frame")
}

func TestMemberWorkload(t *testing.T) {
	assert.Equal(t, "web", memberWorkload("kubepodnotready|prod|web"))
}
