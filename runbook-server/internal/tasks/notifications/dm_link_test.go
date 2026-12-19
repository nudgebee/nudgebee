package notifications

import (
	"testing"

	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/tasks/testutils"

	"github.com/stretchr/testify/assert"
)

func TestBuildWorkflowDmLink(t *testing.T) {
	prev := config.Config.BaseUrl
	config.Config.BaseUrl = "https://app.example.com"
	t.Cleanup(func() { config.Config.BaseUrl = prev })

	assert.Equal(t, "<https://app.example.com/automation/wf-1?accountId=acct-1&utm=slack|*cleanup*>",
		buildWorkflowDmLink("wf-1", "acct-1", "cleanup"))

	assert.Equal(t, "<https://app.example.com/automation/wf-1?utm=slack|*cleanup*>",
		buildWorkflowDmLink("wf-1", "", "cleanup"))

	assert.Equal(t, "", buildWorkflowDmLink("", "acct-1", "cleanup"))

	config.Config.BaseUrl = "https://app.example.com/"
	assert.Contains(t, buildWorkflowDmLink("wf-1", "acct-1", "cleanup"), "<https://app.example.com/automation/wf-1?")
	config.Config.BaseUrl = ""
	assert.Equal(t, "", buildWorkflowDmLink("wf-1", "acct-1", "cleanup"))
}

func TestFooterAutomation(t *testing.T) {
	cases := []struct {
		name      string
		ctx       *testutils.MockTaskContext
		wantID    string
		wantLabel string
	}{
		{"real run links itself", &testutils.MockTaskContext{WfID: "wf-1", WfName: "cleanup"}, "wf-1", "cleanup"},
		{"dry run of a saved automation links the source",
			&testutils.MockTaskContext{WfID: "dry-run-123", WfName: "cleanup", SourceWfID: "wf-1"}, "wf-1", "cleanup (dry run)"},
		{"dry run of an unsaved automation links nothing",
			&testutils.MockTaskContext{WfID: "dry-run-123", WfName: "cleanup"}, "", "cleanup (dry run of an unsaved automation)"},
		{"a real run ignores a stray source id",
			&testutils.MockTaskContext{WfID: "wf-1", WfName: "cleanup", SourceWfID: "wf-2"}, "wf-1", "cleanup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, label := footerAutomation(tc.ctx)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantLabel, label)
		})
	}
}
